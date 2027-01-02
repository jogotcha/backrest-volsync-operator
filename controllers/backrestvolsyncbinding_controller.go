package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	v1 "github.com/garethgeorge/backrest/gen/go/v1"
	"github.com/jogotcha/backrest-volsync-operator/api/v1alpha1"
	"github.com/jogotcha/backrest-volsync-operator/pkg/backrest"
	"github.com/jogotcha/backrest-volsync-operator/pkg/volsync"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	conditionReady = "Ready"

	indexRepositorySecret = "status.resolvedRepositorySecret"
	indexVolSyncKey       = "spec.volsyncKey"
)

type BackrestVolSyncBindingReconciler struct {
	client.Client
	Scheme                *runtime.Scheme
	Recorder              events.EventRecorder
	BackrestClientFactory func(baseURL string, auth backrest.Auth) backrestRepoClient

	OperatorConfig types.NamespacedName

	inflight sync.Map // types.NamespacedName -> struct{}
}

type backrestRepoClient interface {
	AddRepo(ctx context.Context, repo *v1.Repo) (*v1.Config, error)
	DoRepoTask(ctx context.Context, repoID string, task v1.DoRepoTaskRequest_Task) error
}

func (r *BackrestVolSyncBindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Claim before reading status so overlapping calls cannot act on stale markers.
	if _, busy := r.inflight.LoadOrStore(req.NamespacedName, struct{}{}); busy {
		return ctrl.Result{RequeueAfter: 200 * time.Millisecond}, nil
	}
	defer r.inflight.Delete(req.NamespacedName)

	var binding v1alpha1.BackrestVolSyncBinding
	if err := r.Get(ctx, req.NamespacedName, &binding); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !binding.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Conditions are mutated in place. Timestamp pointers are only replaced.
	before := binding.Status
	before.Conditions = slices.Clone(before.Conditions)
	err := r.reconcileBinding(ctx, &binding)
	if !reflect.DeepEqual(before, binding.Status) {
		// Persist partial task progress before returning an error for rate-limited retry.
		if res, statusErr := r.updateStatus(ctx, &binding); statusErr != nil || res.RequeueAfter > 0 {
			return res, statusErr
		}
	}
	return ctrl.Result{}, err
}

func (r *BackrestVolSyncBindingReconciler) reconcileBinding(ctx context.Context, binding *v1alpha1.BackrestVolSyncBinding) error {
	logger := log.FromContext(ctx)
	if cfg, err := LoadOperatorConfig(ctx, r.Client, r.OperatorConfig); err != nil {
		return err
	} else if cfg.Paused {
		if r.Recorder != nil {
			r.Recorder.Eventf(binding, nil, corev1.EventTypeNormal, "Paused", "Reconcile", "Operator is paused by BackrestVolSyncOperatorConfig")
		}
		meta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
			Type:               conditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             "Paused",
			Message:            "Operator is paused by BackrestVolSyncOperatorConfig",
			ObservedGeneration: binding.Generation,
			LastTransitionTime: metav1.Now(),
		})
		binding.Status.ObservedGeneration = binding.Generation
		return nil
	}

	if errs := validateBinding(binding); len(errs) > 0 {
		err := errs.ToAggregate()
		if r.Recorder != nil {
			r.Recorder.Eventf(binding, nil, corev1.EventTypeWarning, "InvalidSpec", "Validate", "Invalid spec; see status.conditions")
		}
		meta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
			Type:               conditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             "InvalidSpec",
			Message:            err.Error(),
			ObservedGeneration: binding.Generation,
			LastTransitionTime: metav1.Now(),
		})
		binding.Status.ObservedGeneration = binding.Generation
		return nil
	}

	vsObj, err := r.getVolSyncObject(ctx, binding)
	if err != nil {
		return r.fail(binding, "VolSyncNotFound", err)
	}

	repoSecretName, err := volsync.RepositorySecretName(vsObj)
	if err != nil {
		return r.fail(binding, "VolSyncMissingRepository", err)
	}

	// Index the reference even if the Secret is missing or invalid.
	binding.Status.ResolvedRepositorySecret = repoSecretName
	var repoSecret corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: repoSecretName}, &repoSecret); err != nil {
		return r.fail(binding, "RepositorySecretNotFound", err)
	}

	inputHash := computeInputHash(binding, vsObj, &repoSecret)
	shouldApplyRepo := binding.Status.LastAppliedInputHash != inputHash || !isReady(binding)
	var marker, syncTime string
	var pending bool
	var markerErr error
	if binding.Spec.Source.Kind == "ReplicationSource" && ptr.Deref(binding.Spec.Repo.TriggerTasksOnSnapshot, false) {
		marker, syncTime, pending, markerErr = volsync.ReplicationSourceCompletionMarker(vsObj)
		pending = pending && !snapshotTaskStateMatches(marker, syncTime, binding.Status.LastSnapshotMarker, binding.Status.LastSnapshotSyncTime)
	}

	var repo *v1.Repo
	if shouldApplyRepo {
		resticRepo, resticPass, env, err := extractResticSecret(&repoSecret, binding.Spec.Repo.EnvAllowlist)
		if err != nil {
			return r.fail(binding, "RepositorySecretInvalid", err)
		}
		repo = &v1.Repo{
			Id:             desiredRepoID(binding),
			Uri:            resticRepo,
			Password:       resticPass,
			Env:            env,
			Flags:          append([]string(nil), binding.Spec.Repo.ExtraFlags...),
			AutoUnlock:     ptr.Deref(binding.Spec.Repo.AutoUnlock, false),
			AutoInitialize: ptr.Deref(binding.Spec.Repo.AutoInitialize, false),
		}

		// Ensure stable ordering so identical inputs do not churn.
		sort.Strings(repo.Env)
		sort.Strings(repo.Flags)
	}

	var brClient backrestRepoClient
	if shouldApplyRepo || pending {
		auth, authErr := r.loadBackrestAuth(ctx, binding)
		if authErr != nil {
			return r.fail(binding, "BackrestAuthInvalid", authErr)
		}
		brClient = r.newBackrestClient(binding.Spec.Backrest.URL, auth)
	}

	if shouldApplyRepo {
		_, err = brClient.AddRepo(ctx, repo)
		if err != nil && repo.AutoInitialize && isAlreadyInitializedError(err) {
			// Backrest can reject auto_initialize after discovering the repo GUID.
			// Registration still needs a successful AddRepo response.
			repo.AutoInitialize = false
			_, err = brClient.AddRepo(ctx, repo)
		}
		if err != nil {
			return r.fail(binding, "BackrestAddRepoFailed", err)
		}

		logger.Info(
			"Backrest repo applied",
			"repoID", repo.Id,
			"volsyncKind", binding.Spec.Source.Kind,
			"volsyncName", binding.Spec.Source.Name,
		)
		if r.Recorder != nil {
			r.Recorder.Eventf(binding, nil, corev1.EventTypeNormal, "Applied", "RegisterRepository", "Repository registered/updated in Backrest")
		}

		now := metav1.Now()
		binding.Status.LastAppliedInputHash = inputHash
		binding.Status.LastApplyTime = &now
		meta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
			Type:               conditionReady,
			Status:             metav1.ConditionTrue,
			Reason:             "Applied",
			Message:            "Repository registered/updated in Backrest",
			ObservedGeneration: binding.Generation,
			LastTransitionTime: now,
		})
	} else if ready := meta.FindStatusCondition(binding.Status.Conditions, conditionReady); ready != nil {
		ready.ObservedGeneration = binding.Generation
	}
	binding.Status.LastErrorHash = ""
	binding.Status.ObservedGeneration = binding.Generation

	if markerErr != nil {
		errHash := hashString(markerErr.Error())
		if binding.Status.LastRepoTaskErrorHash != errHash {
			binding.Status.LastRepoTaskErrorHash = errHash
			if r.Recorder != nil {
				r.Recorder.Eventf(binding, nil, corev1.EventTypeWarning, "TaskTriggerSkipped", "ParseVolSyncStatus", "Unable to parse VolSync completion marker (errorHash=%s)", errHash)
			}
			logger.Info("Unable to parse VolSync completion marker", "errorHash", errHash)
		}
		return nil
	}
	if pending {
		return r.triggerSnapshotTasks(ctx, binding, marker, syncTime, brClient)
	}
	binding.Status.LastRepoTaskErrorHash = ""
	return nil
}

func (r *BackrestVolSyncBindingReconciler) newBackrestClient(baseURL string, auth backrest.Auth) backrestRepoClient {
	if r.BackrestClientFactory != nil {
		return r.BackrestClientFactory(baseURL, auth)
	}
	return backrest.New(baseURL, auth)
}

func (r *BackrestVolSyncBindingReconciler) triggerSnapshotTasks(ctx context.Context, binding *v1alpha1.BackrestVolSyncBinding, marker, syncTime string, brClient backrestRepoClient) error {
	repoID := desiredRepoID(binding)
	enqueue := func(task v1.DoRepoTaskRequest_Task) error {
		if err := brClient.DoRepoTask(ctx, repoID, task); err != nil {
			errHash := hashString(err.Error())
			if r.Recorder != nil && binding.Status.LastRepoTaskErrorHash != errHash {
				r.Recorder.Eventf(binding, nil, corev1.EventTypeWarning, "TaskTriggerFailed", "DoRepoTask", "Failed to enqueue %s for repo %s (errorHash=%s)", task.String(), repoID, errHash)
			}
			binding.Status.LastRepoTaskErrorHash = errHash
			return &sanitizedReconcileError{reason: "TaskTriggerFailed " + task.String(), errorHash: errHash}
		}
		return nil
	}
	if !snapshotTaskStateMatches(marker, syncTime, binding.Status.LastIndexedSnapshotMarker, binding.Status.LastIndexedSnapshotSyncTime) {
		if err := enqueue(v1.DoRepoTaskRequest_TASK_INDEX_SNAPSHOTS); err != nil {
			return err
		}
		binding.Status.LastIndexedSnapshotMarker = marker
		binding.Status.LastIndexedSnapshotSyncTime = syncTime
	}

	if err := enqueue(v1.DoRepoTaskRequest_TASK_STATS); err != nil {
		return err
	}

	now := metav1.Now()
	binding.Status.LastSnapshotMarker = marker
	binding.Status.LastSnapshotSyncTime = syncTime
	binding.Status.LastRepoTaskTriggerTime = &now
	binding.Status.LastRepoTaskErrorHash = ""
	if r.Recorder != nil {
		r.Recorder.Eventf(binding, nil, corev1.EventTypeNormal, "TasksTriggered", "DoRepoTask", "Triggered INDEX_SNAPSHOTS and STATS for repo %s", repoID)
	}
	log.FromContext(ctx).Info(
		"Triggered Backrest repo tasks for snapshot completion",
		"repoID", repoID,
		"namespace", binding.Namespace,
		"name", binding.Name,
	)
	return nil
}

func snapshotTaskStateMatches(marker, syncTime, storedMarker, storedSyncTime string) bool {
	if marker != "" && storedMarker != "" && marker == storedMarker {
		return true
	}
	if syncTime != "" && storedSyncTime != "" && syncTime == storedSyncTime {
		return true
	}
	return false
}

type sanitizedReconcileError struct {
	reason    string
	errorHash string
}

func (e *sanitizedReconcileError) Error() string {
	// Keep the error string safe for logs: no secret material, only the hash.
	return fmt.Sprintf("%s (details omitted; errorHash=%s)", e.reason, e.errorHash)
}

func (r *BackrestVolSyncBindingReconciler) updateStatus(ctx context.Context, binding *v1alpha1.BackrestVolSyncBinding) (ctrl.Result, error) {
	if err := r.Status().Update(ctx, binding); err != nil {
		if apierrors.IsConflict(err) {
			// Requeue quickly on conflict; controller-runtime is moving away from the Requeue boolean.
			return ctrl.Result{RequeueAfter: 200 * time.Millisecond}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *BackrestVolSyncBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()

	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.BackrestVolSyncBinding{}, indexRepositorySecret, func(obj client.Object) []string {
		b, ok := obj.(*v1alpha1.BackrestVolSyncBinding)
		if !ok {
			return nil
		}
		if b.Status.ResolvedRepositorySecret == "" {
			return nil
		}
		return []string{b.Status.ResolvedRepositorySecret}
	}); err != nil {
		return err
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.BackrestVolSyncBinding{}, indexVolSyncKey, func(obj client.Object) []string {
		b, ok := obj.(*v1alpha1.BackrestVolSyncBinding)
		if !ok {
			return nil
		}
		if b.Spec.Source.Kind == "" || b.Spec.Source.Name == "" {
			return nil
		}
		return []string{strings.ToLower(b.Spec.Source.Kind) + "/" + b.Spec.Source.Name}
	}); err != nil {
		return err
	}

	enqueueVolSync := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		key := strings.ToLower(obj.GetObjectKind().GroupVersionKind().Kind) + "/" + obj.GetName()
		return r.bindingRequests(ctx, client.InNamespace(obj.GetNamespace()), client.MatchingFields{indexVolSyncKey: key})
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.BackrestVolSyncBinding{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.BackrestVolSyncOperatorConfig{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			if client.ObjectKeyFromObject(obj) != r.OperatorConfig {
				return nil
			}
			return r.bindingRequests(ctx)
		})).
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			return r.bindingRequests(ctx, client.InNamespace(obj.GetNamespace()), client.MatchingFields{indexRepositorySecret: obj.GetName()})
		})).
		Watches(newVolSyncObject("ReplicationSource"), enqueueVolSync).
		Watches(newVolSyncObject("ReplicationDestination"), enqueueVolSync).
		Complete(r)
}

func (r *BackrestVolSyncBindingReconciler) bindingRequests(ctx context.Context, opts ...client.ListOption) []reconcile.Request {
	var list v1alpha1.BackrestVolSyncBindingList
	if err := r.List(ctx, &list, opts...); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list bindings")
		return nil
	}
	reqs := make([]reconcile.Request, len(list.Items))
	for i := range list.Items {
		reqs[i].NamespacedName = client.ObjectKeyFromObject(&list.Items[i])
	}
	return reqs
}

func (r *BackrestVolSyncBindingReconciler) getVolSyncObject(ctx context.Context, binding *v1alpha1.BackrestVolSyncBinding) (*unstructured.Unstructured, error) {
	obj := newVolSyncObject(binding.Spec.Source.Kind)
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: binding.Spec.Source.Name}, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func (r *BackrestVolSyncBindingReconciler) loadBackrestAuth(ctx context.Context, binding *v1alpha1.BackrestVolSyncBinding) (backrest.Auth, error) {
	if binding.Spec.Backrest.AuthRef == nil || binding.Spec.Backrest.AuthRef.Name == "" {
		return backrest.Auth{}, nil
	}
	var sec corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: binding.Namespace, Name: binding.Spec.Backrest.AuthRef.Name}, &sec); err != nil {
		return backrest.Auth{}, err
	}
	// Supported keys:
	// - token (bearer)
	// - username/password (basic)
	if b, ok := sec.Data["token"]; ok && len(b) > 0 {
		return backrest.Auth{BearerToken: string(b)}, nil
	}
	user := string(sec.Data["username"])
	pass := string(sec.Data["password"])
	if user == "" && pass == "" {
		return backrest.Auth{}, fmt.Errorf("auth secret must contain either 'token' or 'username'/'password'")
	}
	return backrest.Auth{BasicUsername: user, BasicPassword: pass}, nil
}

func (r *BackrestVolSyncBindingReconciler) fail(binding *v1alpha1.BackrestVolSyncBinding, reason string, err error) error {
	errHash := hashString(err.Error())
	binding.Status.LastErrorHash = errHash
	failure := &sanitizedReconcileError{reason: reason, errorHash: errHash}
	changed := meta.SetStatusCondition(&binding.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            failure.Error(),
		ObservedGeneration: binding.Generation,
		LastTransitionTime: metav1.Now(),
	})
	binding.Status.ObservedGeneration = binding.Generation
	if changed && r.Recorder != nil {
		r.Recorder.Eventf(binding, nil, corev1.EventTypeWarning, reason, "ReconcileFailed", "Reconcile failed (errorHash=%s)", errHash)
	}
	return failure
}

func isAlreadyInitializedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already initialized")
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func validateBinding(b *v1alpha1.BackrestVolSyncBinding) field.ErrorList {
	var errs field.ErrorList
	if b.Spec.Backrest.URL == "" {
		errs = append(errs, field.Required(field.NewPath("spec", "backrest", "url"), "required"))
	}
	if b.Spec.Source.Kind != "ReplicationSource" && b.Spec.Source.Kind != "ReplicationDestination" {
		errs = append(errs, field.Invalid(field.NewPath("spec", "source", "kind"), b.Spec.Source.Kind, "must be ReplicationSource or ReplicationDestination"))
	}
	if b.Spec.Source.Name == "" {
		errs = append(errs, field.Required(field.NewPath("spec", "source", "name"), "required"))
	}
	return errs
}

func desiredRepoID(b *v1alpha1.BackrestVolSyncBinding) string {
	if b.Spec.Repo.IDOverride != "" {
		return b.Spec.Repo.IDOverride
	}
	return fmt.Sprintf("volsync-%s-%s-%s", b.Namespace, strings.ToLower(b.Spec.Source.Kind), b.Spec.Source.Name)
}

func extractResticSecret(sec *corev1.Secret, allowlist []string) (repo string, pass string, env []string, err error) {
	repo = strings.TrimSpace(string(sec.Data["RESTIC_REPOSITORY"]))
	pass = string(sec.Data["RESTIC_PASSWORD"])
	if repo == "" {
		return "", "", nil, fmt.Errorf("missing RESTIC_REPOSITORY")
	}
	if pass == "" {
		return "", "", nil, fmt.Errorf("missing RESTIC_PASSWORD")
	}

	allowed := map[string]struct{}{}
	if len(allowlist) > 0 {
		for _, k := range allowlist {
			allowed[k] = struct{}{}
		}
	}

	for k, v := range sec.Data {
		if k == "RESTIC_REPOSITORY" || k == "RESTIC_PASSWORD" {
			continue
		}
		if strings.HasPrefix(k, "RESTIC_") {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[k]; !ok {
				continue
			}
		}
		env = append(env, k+"="+string(v))
	}
	return repo, pass, env, nil
}

func computeInputHash(binding *v1alpha1.BackrestVolSyncBinding, vsObj *unstructured.Unstructured, sec *corev1.Secret) string {
	h := sha256.New()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(binding.Spec.Backrest.URL)
	write(binding.Spec.Source.Kind)
	write(binding.Spec.Source.Name)
	write(desiredRepoID(binding))
	write(fmt.Sprintf("autoUnlock=%v", ptr.Deref(binding.Spec.Repo.AutoUnlock, false)))
	write(fmt.Sprintf("autoInitialize=%v", ptr.Deref(binding.Spec.Repo.AutoInitialize, false)))
	flags := append([]string(nil), binding.Spec.Repo.ExtraFlags...)
	sort.Strings(flags)
	write("flags=" + strings.Join(flags, ","))
	allow := append([]string(nil), binding.Spec.Repo.EnvAllowlist...)
	sort.Strings(allow)
	write("envAllowlist=" + strings.Join(allow, ","))
	write("volsync.uid=" + string(vsObj.GetUID()))
	write("secret.uid=" + string(sec.GetUID()))
	write("secret.rv=" + sec.GetResourceVersion())
	sum := h.Sum(nil)
	return hex.EncodeToString(sum)
}

func isReady(b *v1alpha1.BackrestVolSyncBinding) bool {
	cond := meta.FindStatusCondition(b.Status.Conditions, conditionReady)
	return cond != nil && cond.Status == metav1.ConditionTrue
}
