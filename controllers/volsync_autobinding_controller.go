package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"strings"

	"github.com/jogotcha/backrest-volsync-operator/api/v1alpha1"
	"github.com/jogotcha/backrest-volsync-operator/pkg/volsync"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	annotationAutoBinding = "backrest.garethgeorge.com/binding"
	labelManaged          = "backrest.garethgeorge.com/managed"
	annotationManagedBy   = "backrest.garethgeorge.com/managed-by"
	annotationVolSyncRef  = "backrest.garethgeorge.com/volsync-ref"
)

type VolSyncAutoBindingReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	OperatorConfig types.NamespacedName
}

// VolSyncRequest keeps sources and destinations with the same name distinct in the queue.
type VolSyncRequest struct {
	types.NamespacedName
	Kind string
}

func (r *VolSyncAutoBindingReconciler) Reconcile(ctx context.Context, req VolSyncRequest) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	cfg, err := LoadOperatorConfig(ctx, r.Client, r.OperatorConfig)
	if err != nil {
		return ctrl.Result{}, err
	}
	kind := req.Kind
	if cfg.Paused || cfg.BindingPolicy == BindingPolicyDisabled || !cfg.IsVolSyncKindAllowed(kind) || cfg.DefaultBackrestURL == "" {
		return ctrl.Result{}, nil
	}

	vsObj := newVolSyncObject(kind)
	if err := r.Get(ctx, req.NamespacedName, vsObj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !vsObj.GetDeletionTimestamp().IsZero() || !isAutoBindingAllowed(cfg.BindingPolicy, vsObj) {
		return ctrl.Result{}, nil
	}

	bindingName := desiredBindingName(kind, vsObj.GetName())

	desired := v1alpha1.BackrestVolSyncBinding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: req.Namespace,
			Name:      bindingName,
			Labels: map[string]string{
				labelManaged: "true",
			},
			Annotations: map[string]string{
				annotationManagedBy:  "backrest-volsync-operator",
				annotationVolSyncRef: strings.ToLower(kind) + "/" + vsObj.GetName(),
			},
		},
		Spec: v1alpha1.BackrestVolSyncBindingSpec{
			Backrest: v1alpha1.BackrestConnection{
				URL:     cfg.DefaultBackrestURL,
				AuthRef: cfg.DefaultBackrestAuthRef,
			},
			Source: v1alpha1.VolSyncSourceRef{Kind: kind, Name: vsObj.GetName()},
			Repo:   cfg.DefaultRepo,
		},
	}

	// Match the binding CRD defaults even when the config omits defaultRepo.
	if desired.Spec.Repo.AutoUnlock == nil {
		desired.Spec.Repo.AutoUnlock = ptr.To(false)
	}
	if desired.Spec.Repo.TriggerTasksOnSnapshot == nil {
		desired.Spec.Repo.TriggerTasksOnSnapshot = ptr.To(false)
	}
	setOwnerReference(&desired, vsObj, kind)

	var existing v1alpha1.BackrestVolSyncBinding
	err = r.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: bindingName}, &existing)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.Create(ctx, &desired); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("Created BackrestVolSyncBinding", "binding", desired.Name, "volsyncKind", kind, "volsyncName", vsObj.GetName())
			if r.Recorder != nil {
				r.Recorder.Eventf(vsObj, nil, corev1.EventTypeNormal, "BindingCreated", "CreateBinding", "Created BackrestVolSyncBinding %s", desired.Name)
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Do not modify user-managed bindings.
	if existing.Labels[labelManaged] != "true" {
		logger.Info("Binding exists but is not managed; skipping", "binding", existing.Name)
		return ctrl.Result{}, nil
	}

	// Normalization can map different names (e.g. db.prod and db-prod) to one
	// binding. Never transfer it between owners on successive watch events.
	if owner := metav1.GetControllerOf(&existing); owner != nil &&
		(owner.Kind != kind || owner.Name != vsObj.GetName() || owner.APIVersion != volsync.Group+"/"+volsync.Version) {
		logger.Info("Binding name already belongs to another object", "binding", bindingName, "owner", owner.Name, "requested", vsObj.GetName())
		if r.Recorder != nil {
			r.Recorder.Eventf(vsObj, nil, corev1.EventTypeWarning, "BindingNameConflict", "CreateBinding", "Binding %s already has a different owner. Use a manual binding.", bindingName)
		}
		return ctrl.Result{}, nil
	}

	if reflect.DeepEqual(existing.Spec, desired.Spec) &&
		reflect.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) &&
		existing.Annotations[annotationManagedBy] == desired.Annotations[annotationManagedBy] &&
		existing.Annotations[annotationVolSyncRef] == desired.Annotations[annotationVolSyncRef] {
		return ctrl.Result{}, nil
	}

	mutated := existing.DeepCopy()
	mutated.Spec = desired.Spec
	mutated.OwnerReferences = desired.OwnerReferences
	if mutated.Annotations == nil {
		mutated.Annotations = map[string]string{}
	}
	for key, value := range desired.Annotations {
		mutated.Annotations[key] = value
	}
	if err := r.Patch(ctx, mutated, client.MergeFrom(&existing)); err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(vsObj, nil, corev1.EventTypeNormal, "BindingUpdated", "UpdateBinding", "Updated BackrestVolSyncBinding %s", mutated.Name)
	}

	return ctrl.Result{}, nil
}

func newVolSyncObject(kind string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: volsync.Group, Version: volsync.Version, Kind: kind})
	return obj
}

func (r *VolSyncAutoBindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	enqueue := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []VolSyncRequest {
		return []VolSyncRequest{{NamespacedName: client.ObjectKeyFromObject(obj), Kind: obj.GetObjectKind().GroupVersionKind().Kind}}
	})
	// Snapshot status changes are handled by the binding controller.
	filter := builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetUID() != e.ObjectNew.GetUID() ||
			e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			e.ObjectOld.GetAnnotations()[annotationAutoBinding] != e.ObjectNew.GetAnnotations()[annotationAutoBinding]
	}})
	return builder.TypedControllerManagedBy[VolSyncRequest](mgr).
		Named("volsync-autobinding").
		Watches(newVolSyncObject("ReplicationSource"), enqueue, filter).
		Watches(newVolSyncObject("ReplicationDestination"), enqueue, filter).
		Watches(&v1alpha1.BackrestVolSyncBinding{}, handler.TypedEnqueueRequestsFromMapFunc(requestsForManagedBinding),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.BackrestVolSyncOperatorConfig{}, handler.TypedEnqueueRequestsFromMapFunc(r.requestsForConfig)).
		Complete(r)
}

// Repair managed binding drift or deletion without relying on VolSync status updates.
func requestsForManagedBinding(_ context.Context, obj client.Object) []VolSyncRequest {
	if obj.GetLabels()[labelManaged] != "true" {
		return nil
	}
	owner := metav1.GetControllerOf(obj)
	if owner == nil || owner.APIVersion != volsync.Group+"/"+volsync.Version ||
		(owner.Kind != "ReplicationSource" && owner.Kind != "ReplicationDestination") {
		return nil
	}
	return []VolSyncRequest{{
		NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: owner.Name},
		Kind:           owner.Kind,
	}}
}

func (r *VolSyncAutoBindingReconciler) requestsForConfig(ctx context.Context, obj client.Object) []VolSyncRequest {
	if client.ObjectKeyFromObject(obj) != r.OperatorConfig {
		return nil
	}
	cfg, err := operatorConfigSnapshot(obj.(*v1alpha1.BackrestVolSyncOperatorConfig))
	if err != nil || cfg.Paused || cfg.BindingPolicy == BindingPolicyDisabled || cfg.DefaultBackrestURL == "" {
		return nil
	}
	var requests []VolSyncRequest
	for _, kind := range []string{"ReplicationSource", "ReplicationDestination"} {
		if !cfg.IsVolSyncKindAllowed(kind) {
			continue
		}
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(schema.GroupVersionKind{Group: volsync.Group, Version: volsync.Version, Kind: kind + "List"})
		if err := r.List(ctx, &list); err != nil {
			log.FromContext(ctx).Error(err, "Failed to list VolSync objects", "kind", kind)
			continue
		}
		for i := range list.Items {
			item := &list.Items[i]
			if isAutoBindingAllowed(cfg.BindingPolicy, item) {
				requests = append(requests, VolSyncRequest{NamespacedName: client.ObjectKeyFromObject(item), Kind: kind})
			}
		}
	}
	return requests
}

func isAutoBindingAllowed(policy BindingGenerationPolicy, vsObj *unstructured.Unstructured) bool {
	v := strings.TrimSpace(vsObj.GetAnnotations()[annotationAutoBinding])
	v = strings.ToLower(v)
	if v == "false" || v == "0" || v == "no" {
		return false
	}
	if policy == BindingPolicyAll {
		return true
	}
	// Annotated policy
	return v == "true" || v == "1" || v == "yes"
}

func desiredBindingName(kind, volsyncName string) string {
	prefix := "bvsb-rs-"
	if kind == "ReplicationDestination" {
		prefix = "bvsb-rd-"
	}
	name := dns1123Safe(prefix + volsyncName)
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(prefix + volsyncName))
	suffix := hex.EncodeToString(sum[:])[:8]
	trim := 63 - 1 - len(suffix)
	if trim < 1 {
		return name[:63]
	}
	return name[:trim] + "-" + suffix
}

func dns1123Safe(s string) string {
	s = strings.ToLower(s)
	sb := strings.Builder{}
	sb.Grow(len(s))
	lastDash := false
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if ok {
			sb.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			sb.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(sb.String(), "-")
	if out == "" {
		return "x"
	}
	return out
}

func setOwnerReference(binding *v1alpha1.BackrestVolSyncBinding, vsObj *unstructured.Unstructured, kind string) {
	// Garbage collection needs no blocking owner reference or VolSync finalizer permissions.
	binding.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: volsync.Group + "/" + volsync.Version,
			Kind:       kind,
			Name:       vsObj.GetName(),
			UID:        vsObj.GetUID(),
			Controller: ptr.To(true),
		},
	}
}
