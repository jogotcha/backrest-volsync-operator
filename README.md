# backrest-volsync-operator (prototype)

Kubernetes operator that connects [VolSync](https://volsync.readthedocs.io/) [restic](https://restic.net/) repositories (`ReplicationSource`/`ReplicationDestination`) to a [Backrest](https://github.com/garethgeorge/backrest) instance.

## Prerequisites

- [VolSync](https://volsync.readthedocs.io/en/stable/installation/index.html) installed in the cluster with at least one `ReplicationSource` or `ReplicationDestination` using a restic repository.
- A running [Backrest](https://github.com/garethgeorge/backrest) instance reachable from within the cluster.

## What it does

- Watches `BackrestVolSyncBinding` resources and ensures the referenced [VolSync](https://volsync.readthedocs.io/) repository is registered/configured in [Backrest](https://github.com/garethgeorge/backrest).
- Optionally auto-creates managed bindings for VolSync objects when enabled via `BackrestVolSyncOperatorConfig`.

## Limitations

- The operator leaves repositories in Backrest when a binding is deleted.
- Authentication headers are tested against a local Connect handler. Compatibility with a live Backrest authentication setup remains unverified.

## Custom Resources

- `BackrestVolSyncBinding` (`bvb`): binds one VolSync object to one Backrest repo.
- `BackrestVolSyncOperatorConfig`: optional operator-wide config (pause switch + auto-binding defaults/policy).

## Install (Helm)

The Helm chart is in `charts/backrest-volsync-operator`.

```sh
helm install backrest-volsync-operator ./charts/backrest-volsync-operator -n backups --create-namespace
```

To enable auto-binding, set `operatorConfig.create=true` and configure a default Backrest URL:

```sh
helm upgrade --install backrest-volsync-operator ./charts/backrest-volsync-operator -n backups \
	--set operatorConfig.create=true \
	--set operatorConfig.defaultBackrest.url=http://backrest.backups.svc:9898
```

## Usage

### Manual binding

Create a `BackrestVolSyncBinding` (example: `charts/backrest-volsync-operator/examples/backrestvolsyncbinding.yaml`).

To enqueue Backrest repo tasks after new ReplicationSource snapshots, set:

- `spec.repo.triggerTasksOnSnapshot: true`

When enabled, the operator queues `INDEX_SNAPSHOTS` then `STATS` for each new completion marker it observes. If Backrest rejects a task, the controller retries with exponential backoff. Once the binding records a successful indexing request, the controller retries only `STATS` for that snapshot.

The `Ready` condition tracks repository registration. Check `status.lastRepoTaskErrorHash` and the binding events for task failures. A restart or failed status write between enqueueing a task and recording it can cause a duplicate request.

```sh
kubectl apply -f charts/backrest-volsync-operator/examples/backrestvolsyncbinding.yaml
```

### Auto-binding

1. Create a `BackrestVolSyncOperatorConfig` (example: `charts/backrest-volsync-operator/examples/operatorconfig.yaml`).
2. Set `spec.bindingGeneration.policy` to `Annotated` or `All`.
3. If using `Annotated`, add annotation `backrest.garethgeorge.com/binding="true"` to eligible VolSync objects.

A source and destination can share a namespace and name. For example, `demo` produces independent bindings named `bvsb-rs-demo` and `bvsb-rd-demo` when both kinds are eligible. If two objects of the same kind map to the same generated name (for example, `db.prod` and `db-prod`), the first owner keeps the binding. Create a manual binding with a distinct name for the object reporting `BindingNameConflict`.

## Access to credentials

The operator reads repository and authentication Secrets in the binding's namespace and sends credentials to the configured Backrest URL. Restrict permission to edit bindings, operator configuration and eligible VolSync objects to trusted users. Set `spec.repo.envAllowlist` to a nonempty list to limit which extra Secret keys are forwarded. With an empty list, the operator forwards every key outside the `RESTIC_` prefix.

## Screenshots

Example Backrest views after the operator has registered a VolSync repository and indexed its snapshots:

### Repository tree view

![Backrest repository tree view showing indexed VolSync snapshots](docs/screenshots/backrest-repo-tree-view.png)

### Repository stats view

![Backrest repository stats view showing snapshot count, size, compression ratio, and blob count](docs/screenshots/backrest-repo-stats-view.png)

## Development

```sh
make test         # run unit tests
make lint         # run golangci-lint (skipped if not installed)
make docker-build # build the operator image
```

## Release automation

This repository uses Release Please to create releases, then publishes artifacts in the same workflow run:

- Image publish: `.github/workflows/release-please.yaml` calls `.github/workflows/ghcr-build-push.yaml` when the root release is created
- Helm chart publish: `.github/workflows/release-please.yaml` calls `.github/workflows/helm-chart-publish-oci.yaml` when the chart release is created

Tag-triggered workflows still exist for manual/standalone runs:

- Chart publish via tags: `.github/workflows/helm-chart-publish-oci.yaml` on tags like `chart-v0.2.1`
