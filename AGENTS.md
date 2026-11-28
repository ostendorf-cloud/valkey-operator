# valkey-operator

Kubernetes operator for Valkey. It manages standalone, sentinel and cluster topologies and ACL
users.

The global baseline already applies here and is not repeated below.

## Layout

The tree grows with the port from the earlier version of this operator. Target layout:

- `cmd/valkey-operator` starts the manager. Wiring only.
- `api/v1alpha1` holds the CRD types. Shared fields live in `ValkeyCommonSpec`, embedded inline.
- `internal/valkey` is the Valkey domain: names, labels, valkey.conf rendering, slot arithmetic,
  image resolution and the builders that turn a spec into Kubernetes objects. No Kubernetes client.
- `internal/client` is the only place that speaks the Valkey admin protocol.
- `internal/controller` holds one reconciler per kind plus the shared steps.
- `config/` holds the kustomize bases for RBAC and the generated CRDs.
- `charts/valkey-operator` deploys the manager and ships the CRDs.
- `test/e2e` runs the topologies against kind behind the `e2e` build tag.
- `docs/` holds operations pages for users.

## Commands

- `mise install` installs the pinned tools.
- `task check` runs every check.
- `task --list` shows the single targets.

## Constraints

- The members are the source of truth. Status is display only and never an input.
  A split primary is reported and not reconciled.
- Every client connection to a member uses the instance's TLS settings, on every code path.
- Owned objects go through server side apply with one field owner. A second pass with unchanged
  input writes nothing, which the envtest suite asserts by comparing `resourceVersion`.
- A generated password Secret is created with `Create` and handles `AlreadyExists`. Never apply it.
- Member StatefulSets use `OnDelete`. The operator deletes pods one at a time and fails the primary
  over first. `kubectl rollout restart` does nothing.
- The client Service selects the primary through a role label the reconciler maintains.
- Kubebuilder RBAC markers, `config/rbac` and the chart ClusterRole stay in step.
  A change to one changes the others.
- Protocol behaviour is checked against Valkey sources or documentation before the code relies on
  it. The reason goes in a comment next to it.
- Generated artifacts (CRDs, RBAC, deepcopy) come from `controller-gen`. Never hand edit them.
- The CRD group `valkey.ostendorf.cloud` and the four kinds are stable. Do not rename them.
- Every Go file carries the Apache-2.0 license header.
- The repository is public. A finding about a vulnerability never goes into an issue, a pull
  request or a commit message in detail. Use a draft security advisory.
