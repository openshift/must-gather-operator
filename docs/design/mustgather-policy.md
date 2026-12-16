# Design: MustGatherPolicy

**Module**: `api/v1alpha1/mustgatherpolicy_types.go`
**Enhancement**: [must-gather-operator-policy](https://github.com/openshift/enhancements/pull/2094)

## Preconditions

- The `MustGatherPolicy` CRD is installed and serves only `operator.openshift.io/v1alpha1`, which is the storage version.
- Phase 1 is a cluster-scoped singleton: `metadata.name` must be `cluster` (CEL-enforced).
- The kind has no status subresource. `MustGather.status` is where a later controller records the applied policy.

## Invariants

- Creating a `MustGatherPolicy` is opt-in. With no policy object, MustGather upload behavior is unchanged and `MustGather.status.inheritsPolicy` stays unset.
- `spec` contains only `uploadTargets`. Storage, resources, networkPolicy, and `allowUserOverrides` are not part of this version.
- When `spec` or `spec.uploadTargets` is omitted or empty, the API contract permits no upload target.
- When `spec.uploadTargets` is set, its shape is:
  - `allowedTypes` lists permitted upload methods (`SFTP` today). An omitted or empty list permits no upload type.
  - `sftp.allowedHosts` lists permitted SFTP hostnames and may only be set when `SFTP` is in `allowedTypes` (CEL-enforced). When `SFTP` is allowed and `sftp` or `allowedHosts` is omitted or empty, no SFTP host is permitted.
- The canonical default MustGather SFTP hostname remains the `+default` literal `sftp.access.redhat.com` on `SFTPSpec.Host` in both MustGather versions. Those two markers must stay identical.
- This change does not enforce the allow list. MustGather reconciliation is unchanged until a follow-up controller applies the policy and writes `status.inheritsPolicy`.

## Rationale

- The enhancement ships the singleton on `v1alpha1` and reserves `v1` for multiple named policies plus `spec.inheritsPolicy` selection. Publishing the full policy on `v1` now would freeze a schema that phase expects to change.
- Only `uploadTargets` is introduced. The other enhancement fields have no controller in this change; leaving them off the CRD avoids an unenforced storage, resource, and NetworkPolicy API.
- `allowedTypes` plus the per-type sub-field (`sftp.allowedHosts`) keep method allowlisting separate from destination allowlisting, so a later S3 or HTTP target can add an enum value and a sibling struct.
- Optional Go fields are pointers (`*MustGatherPolicySpec`, `*UploadTargetPolicy`, `*int64` on MustGather status). kube-api-linter requires that. JSON still omits an unset field. `inheritsPolicy` embeds `corev1.ObjectReference` and keeps `observedGeneration` beside it, because `ObjectReference` has no generation field. The upstream type is reused so a later policy kind is recorded with the same fields. `MustGatherPolicy` has no status, so the controller tracks both `resourceVersion` and `observedGeneration`. It records `apiVersion`, `kind`, `name`, `uid`, and `resourceVersion`. `namespace` and `fieldPath` stay empty. Every `ObjectReference` field is optional, so the controller chooses what to write.
- Policy status is omitted. Nothing reconciles the policy object, so an empty status would not report rollout. `MustGather.status.observedGeneration` and `status.inheritsPolicy` are the observation points, and they are defined on both MustGather versions.

## Trade-offs

- An empty `allowedHosts` after opting into `uploadTargets` means no SFTP host is permitted. Administrators who want the managed endpoint must list `sftp.access.redhat.com` explicitly.
- Once enforcement exists, a policy object with `uploadTargets` omitted denies uploads. It is not a no-op. Until that controller lands, creating the object does not change running gathers.
- Controllers import `api/v1` only (`prefer-v1-api`). A later reconciler that reads this kind has to be allowed to import `api/v1alpha1`, or the kind has to be promoted.
- `inheritsPolicy` includes `namespace` and `fieldPath` because those fields belong to `corev1.ObjectReference`. They stay empty for this cluster-scoped policy.
- Runtime enforcement of `uploadTargets`, and population of `MustGather.status.inheritsPolicy`, are a follow-up. This change is the API, CRD, and example.
