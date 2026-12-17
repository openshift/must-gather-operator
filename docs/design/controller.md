# Design: MustGather reconciler

**Module**: `controllers/mustgather/mustgather_controller.go`
**Architecture**: [components.md](../../harness-evals/harness-docs/architecture/components.md)

## Preconditions

- The manager scheme includes `operator.openshift.io/v1` and `v1alpha1`, plus `config/v1` and `image/v1` for proxy and ImageStream resolution.
- `DEFAULT_MUST_GATHER_IMAGE` and `OPERATOR_IMAGE` are set before a Job that needs gather or upload is created.
- The ServiceAccount named in the CR exists in the CR namespace.
- When `uploadTarget` is SFTP, the referenced Secret has non-empty `username` and `password` keys and SFTP connectivity has been validated.
- When a `MustGatherPolicy/cluster` object exists, the MustGather SFTP host has passed the allowlist check (see [mustgather-policy.md](mustgather-policy.md)).
- `OPERATOR_SERVICE_ACCOUNT` is available so the controller can reject using its own SA on a CR in the operator namespace.

## Invariants

- There is exactly one reconciler for the full MustGather lifecycle. Job create, status, cleanup, and finalizer handling stay in this loop.
- Secrets are referenced in place via `SecretKeyRef` from the CR namespace. The operator never copies Secrets. Only a trusted CA ConfigMap is replicated into the CR namespace.
- The controller rejects its own ServiceAccount when the CR is in the operator namespace. Gather must not run with the operator's credentials.
- Cleanup is event-driven (Job success/failure in the same reconcile, and CR deletion via the finalizer). There is no GC timer.
- Cleanup is skipped while `retainResourcesOnCompletion` is true. On CR deletion, the finalizer still skips explicit cleanup when retention is enabled (owned objects may then fall to Kubernetes GC).
- Trusted CA ConfigMap copies use ownerReferences. The ConfigMap is deleted only when this CR was the last owner.
- `MetricMustGatherTotal` increments after a successful Job create. `MetricMustGatherErrors` increments when reconcile observes `Job.Status.Failed > backoffLimit`, before `handleJobCompletion`. If completion cleanup then fails, `ManageError` requeues and the error counter can increment again. Neither counter increments for terminal validation failures.
- On terminal Job failure, `buildJobFailureReason` lists Pods in the Job namespace with `job-name=<Job name>`, inspects the newest Pod, and prefers a non-zero gather container exit code over an upload container exit code. Exit 124 or 137 is reported as a gather timeout, except `OOMKilled`, which is reported as a gather failure. A failed upload is reported with its exit code. If the Pod lookup fails or has no usable terminated status, the status reason falls back to `MustGather Job pods failed`.
- Terminal validation failures (`setValidationFailureStatus`) set `Completed=true` and return without requeue. The spec cannot change, so retrying is pointless. Policies are reconciled before validation runs, so such a request can leave its per-request policy behind: it selects no Pod because no Job was created, and its owner reference collects it with the CR. The policy reconcile is a no-op for any request with `Completed=true`, so the leftover is never repaired or recreated, but the first failing pass still creates it — status is empty until that pass records the failure.
- SFTP host allowlist enforcement runs before the Secret is read and before credential dial and Job create. The policy read uses the uncached API reader, so a missing CRD returns `meta.IsNoMatchError` without starting an informer. A nil reader uses the cached client. A missing `MustGatherPolicy`, or an unserved MustGatherPolicy CRD/kind (`meta.IsNoMatchError`), leaves hosts unconstrained. A policy object with `uploadTargets` omitted permits no upload destination. Failures are terminal via `setValidationFailureStatus`. The reconcile that computes the SFTP Job copies the MustGatherPolicy it read into `status.inheritsPolicy` (`apiVersion`, `kind`, `name`, `uid`, `resourceVersion`, `observedGeneration`) on the status update that ends that reconcile. It does not read the policy again for the write. No policy object clears the field on that computation. A reconcile that finds the Job already present leaves `inheritsPolicy` unchanged. The reconciler does not write `status.observedGeneration` and does not create a replacement Job when the policy later drifts.
- The MustGatherPolicy watch is registered only when discovery lists `mustgatherpolicies` in `operator.openshift.io/v1alpha1` during controller setup. A missing group version is not served. A discovery error fails setup. When the watch is registered, `MustGatherPolicy/cluster` create, delete, and generation changes enqueue MustGathers that are not completed and do not yet have a Job. Other policy names do not. That reconcile applies the allowlist once. An existing Job is not enqueued and keeps the `inheritsPolicy` revision recorded when it was created. A completed request, including an allowlist rejection, is not enqueued and is not retried. A MustGather list error is logged and that policy event is not retried.
- A completed CR retries ordinary cleanup without recreating its Job. Retained completed requests perform no explicit cleanup. Resource events cannot repeat collection.
- Policies are reconciled on every pass for an unfinished request, before the Job is looked up, so the same code path creates them ahead of Job creation and repairs them while the Job runs. The reconcile does not inspect the Job.
- The namespace must have the managed `must-gather-default` NetworkPolicy. It has no CR owner, is reused across requests, and is never updated. Foreign ownership, provenance or spec conflicts block creation without overwriting the policy. A cluster ValidatingAdmissionPolicy (`protect-must-gather-default-networkpolicy`) denies UPDATE of that name when `must-gather.openshift.io/managed-by=must-gather-operator`. Unlabeled same-name objects, CREATE, DELETE, and other NetworkPolicy names are not covered. Namespace garbage collection and user deletes can remove the object; an unfinished MustGather recreates a missing baseline from the NetworkPolicy watch.
- Baseline Pod selection permits only OpenShift DNS TCP/UDP 53/5353 and TCP 6443 egress, with no ingress. Port-based permissions do not identify the remote application; other policies can grant additional access, and enforcement requires a supporting CNI.
- A per-request policy permits sorted, deduplicated SFTP/proxy TCP ports. It is deleted when neither upload nor a nonempty proxy is configured, so a policy that outlives its reason for existing does not keep granting egress. Owner UID and management marker are required before updating a policy; same-name foreign objects block creation without adoption.
- Invalid immutable SFTP destination ports fail terminally through the existing validation status/event path. Invalid operator proxy configuration and policy API errors remain retryable. Policy errors never include credential-bearing proxy URLs.
- Temporary policy cleanup verifies the current controller-owner UID and uses a deletion UID precondition. It runs even when the Job is missing or foreign; it never removes the shared baseline or another request's policy. Retention skips explicit policy cleanup along with Job cleanup; normal owner-reference GC still applies on CR deletion.
- Filtered NetworkPolicy events enqueue the controller-owned MustGather for upload policies, and every MustGather in the namespace for `must-gather-default`. The enqueued reconcile repairs both policies. Completed CRs never resurrect policies: Reconcile returns before the policy reconcile, and the policy reconcile independently no-ops on `Completed=true` so a policy event arriving mid-cleanup cannot undo it. A request whose Job completes in the same pass may still repair a policy that cleanup then deletes.
- Desired proxy ports always follow the operator's current proxy settings, not the environment frozen into a running upload container. Changing the operator proxy mid-collection therefore rewrites the policy to the new port while the in-flight upload still dials the old one, which can block that upload; the next request uses the new setting throughout. Gather receives no injected proxy environment.

## Rationale

- In-place Secret refs avoid a cluster-wide copy of case-management credentials. The Job Pod reads the Secret from the CR namespace at schedule time.
- The operator-SA guard exists because the operator SA is not a gather identity; using it would over-privilege collection and confuse RBAC reviews.
- Cleanup in the completion reconcile (instead of a TTL controller) keeps one-shot semantics: when the Job is done, owned Pods and the Job go away unless the user asked to retain them.
- `ManageError` is not used for every transient Get failure: writing a condition and event on each retry churns the API server. Transient errors requeue; validation failures are terminal.

## Trade-offs

- Secret data can change after the controller validated it and before the Pod starts (`SecretKeyRef` resolves at schedule time). CEL freezes the Secret *name*, not the Secret *data*.
- The policy watch is decided once at setup. A CRD installed after the process starts is not watched until restart. Job creation still reads the policy. If discovery lists the resource and the CRD is removed before the informer's first list finishes, controller startup still fails.
- On cleanup failure during deletion, the reconciler returns an error and keeps the finalizer so Kubernetes retries. Deletion stays blocked until cleanup succeeds. A prolonged API outage delays CR removal; this path does not drop the finalizer and leave owned Jobs or Pods unreferenced.
- `MetricMustGatherErrors` is not gated on first observation. A failed Job whose completion cleanup keeps failing will over-count.
- Failure reasons are best effort: Pod lookup happens before completion cleanup, but a Pod listing error, absent Pod, or missing terminated status leaves only the generic reason. Cleanup can then remove the Pod that supplied a detailed reason.
