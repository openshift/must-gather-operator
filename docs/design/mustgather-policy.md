# Design: MustGatherPolicy

**Module**: `api/v1alpha1/mustgatherpolicy_types.go`, allowlist enforcement in `controllers/mustgather/policy_allowlist.go` and `mustgather_controller.go`, custom rules in `controllers/mustgather/custom_networkpolicy.go`
**Enhancement**: [must-gather-operator-policy](https://github.com/openshift/enhancements/pull/2094)

## Preconditions

- When installed, the `MustGatherPolicy` CRD serves only `operator.openshift.io/v1alpha1`, which is the storage version. Controller setup does not require the CRD. The watch is added only when discovery lists `mustgatherpolicies` in that group version.
- Phase 1 is a cluster-scoped singleton: `metadata.name` must be `cluster` (CEL-enforced).
- The kind has no status subresource. `MustGather.status.inheritsPolicy` records the MustGatherPolicy object observed when an SFTP upload is evaluated.
- The operator ServiceAccount can `get`, `list`, and `watch` `mustgatherpolicies`.

## Invariants

- Creating a `MustGatherPolicy` is opt-in. The allowlist reads it with the uncached API reader. With no policy object, or when the CRD/kind is not yet served (`meta.IsNoMatchError` on Get), MustGather upload behavior is unchanged and `MustGather.status.inheritsPolicy` stays unset. Transient Get failures still requeue. A nil API reader uses the cached client.
- `spec` supports `uploadTargets` and `networkPolicy`. Storage, resources, and `allowUserOverrides` are not part of this version.
- `spec` is required. An object without `spec` is rejected. When `spec.uploadTargets` is omitted or empty, the API contract permits no upload target.
- When `spec.uploadTargets` is set, its shape is:
  - `allowedTypes` lists permitted upload methods (`SFTP` today). An omitted or empty list permits no upload type.
  - `sftp.allowedHosts` lists permitted SFTP hosts and may only be set when `SFTP` is in `allowedTypes` (CEL-enforced). When `SFTP` is allowed and `sftp` is omitted, no SFTP host is permitted. When `sftp` is set, `allowedHosts` is required and must list at least one host and at most 32. Each entry is at most 253 characters and must be an IPv4 address, an IPv6 address, or a lowercase RFC 1123 hostname (CEL on the list items: `isIP` or `format.dns1123Subdomain`). Admission rejects uppercase hostnames, wildcards, and `host:port` values.
- The canonical default MustGather SFTP hostname remains the `+default` literal `sftp.access.redhat.com` on `SFTPSpec.Host` in both MustGather versions. Those two markers must stay identical to `defaultSFTPHost`. The effective host is `uploadTarget.sftp.host` when set and non-blank; otherwise that default. Allowlist checks, pre-flight dial, and the Job upload `host` env all use `effectiveSFTPHost`.
- Allowlist checks run before the Secret is read, before SFTP credential dial, and before Job create. A rejection is terminal via `setValidationFailureStatus`. The effective host must match an `allowedHosts` entry exactly.
- The reconcile that computes the SFTP Job records the MustGatherPolicy it read for that computation in `status.inheritsPolicy` on the status update that ends the reconcile. The copy is `apiVersion`, `kind`, `name`, `uid`, `resourceVersion`, and `observedGeneration`. The status update does not read the policy again. A missing policy object or an unserved CRD clears `inheritsPolicy` on that computation. A later reconcile that finds the Job already present does not change `inheritsPolicy`, including when the policy object has since drifted. The controller does not create a replacement Job for that drift.

## Rationale

- The enhancement ships the singleton on `v1alpha1` and reserves `v1` for multiple named policies plus `spec.inheritsPolicy` selection. Publishing the full policy on `v1` now would freeze a schema that phase expects to change.
- The controller evaluates upload and network configuration independently. A network-only policy still denies SFTP uploads because it omits `uploadTargets`.
- `allowedTypes` plus the per-type sub-field (`sftp.allowedHosts`) keep method allowlisting separate from destination allowlisting, so a later S3 or HTTP target can add an enum value and a sibling struct.
- `spec` is required (`+required`) and a pointer (`*MustGatherPolicySpec`, `json:"spec,omitempty"`). `MustGatherPolicySpec` has no required fields, so kube-api-linter rejects a non-pointer required spec. The pointer keeps an empty spec distinct from an omitted one, and the CRD rejects an object that omits spec. Other optional Go fields are also pointers (`*UploadTargetPolicy`, `*int64` on MustGather status). JSON omits an unset pointer. `inheritsPolicy` embeds `corev1.ObjectReference` and keeps `observedGeneration` beside it, because `ObjectReference` has no generation field. The upstream type is reused so a later policy kind is recorded with the same fields. `MustGatherPolicy` has no status, so the controller tracks both `resourceVersion` and `observedGeneration`. It records `apiVersion`, `kind`, `name`, `uid`, and `resourceVersion`. `namespace` and `fieldPath` stay empty. Every `ObjectReference` field is optional, so the controller chooses what to write.
- Policy status is omitted. Nothing reconciles the policy object, so an empty status would not report rollout. `MustGather.status.observedGeneration` and `status.inheritsPolicy` are the observation points, and they are defined on both MustGather versions. `inheritsPolicy` is written from the object used for the allowlist. `status.observedGeneration` is written by the reconciler on every status update for a live CR.

## Trade-offs

- Omitting `sftp` after allowing `SFTP` permits no SFTP host. When `sftp` is set, `allowedHosts` must list at least one host. Administrators who want the managed endpoint must list `sftp.access.redhat.com` explicitly.
- `allowedHosts` accepts an IP address or a lowercase RFC 1123 hostname. `SFTPSpec.Host` can still include a port or a bracketed IPv6 address, and those strings cannot be named in this allow list.
- `allowedHosts` is capped at 32 entries of 253 characters so the per-item CEL rule stays inside the CRD admission cost budget. A longer list or a longer entry is rejected.
- A policy object with `uploadTargets` omitted denies uploads. It is not a no-op. With no policy object, uploads stay unconstrained.
- Controllers import `api/v1` only (`prefer-v1-api`). Files that need the policy kind import `api/v1alpha1` with a `//nolint:depguard` comment on the import, because that is the served policy version. The exception lives on the import, not in a file list in `.golangci.yml`.
- `inheritsPolicy` includes `namespace` and `fieldPath` because those fields belong to `corev1.ObjectReference`. They stay empty for this cluster-scoped policy.
- The MustGatherPolicy watch is registered only when discovery lists the CRD during controller setup. A discovery error fails setup. A missing group version skips the watch, so startup does not wait on a list for a CRD that is not installed. A CRD installed after the process starts is not watched until restart. Job creation still reads the policy. If discovery lists the resource and the CRD is removed before the informer's first list finishes, controller startup still fails.
- When that watch is registered, creating, deleting, or changing the generation of `MustGatherPolicy/cluster` enqueues every MustGather whose `status.completed` is not `true`. The allowlist active on the reconcile that creates the Job is honored once. A request whose Job already exists is also enqueued, but Reconcile returns on the Job-exists path without re-reading the policy, so that Job keeps the `inheritsPolicy` revision observed when it was created. A completed request, including an allowlist rejection, is not enqueued and is not retried. A MustGather list error is logged and that policy event is not retried.
- Treating an unserved CRD as unconstrained prefers availability during upgrade over fail-closed allowlisting until the CRD appears.
- If the status update after Job create fails, the retry finds the Job and does not backfill `inheritsPolicy`. Reading the policy on that retry could record a newer revision than the one that was applied.

## Custom network rules

`spec.networkPolicy.spec` requires at least one ingress or egress rule. If supplied, `policyTypes` must include every configured direction. Otherwise the controller infers directions from the rules. The schema omits the top-level pod selector. Peer selectors, ports and IP blocks use Kubernetes NetworkPolicy rule types. Kubernetes validates the resulting NetworkPolicy when the operator creates it, including port ranges and protocols.

Before starting a Job, the operator creates or reuses `must-gather-custom` in the request namespace. The selector matches `must-gather.openshift.io/network-policy=default`. An allowance applies to all matching pods there, including any already running. Other policies continue to contribute their own allowances. The independent policy read may see a newer revision than SFTP validation. Only the SFTP snapshot is recorded in `status.inheritsPolicy`.

### Draft lifecycle

The shared policy has the operator management label and no owner reference. A matching policy can be reused across requests. A conflicting object is left untouched and blocks new Jobs when custom rules are configured. A managed policy left behind after rules are removed also blocks new Jobs to avoid silently reusing stale allowances. Inspect the conflicting object and active gathers before manually retiring a stale policy.

This draft does not edit or delete the shared policy, reconcile changes into an existing Job, or repair drift during a run. A later Job can recreate a missing policy. Existing allowances can persist after the cluster profile is removed. Ownership, cleanup after the last gather, and live updates remain open for team review.
