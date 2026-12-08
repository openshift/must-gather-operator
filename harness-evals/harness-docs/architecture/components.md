# Must-Gather Operator — Architecture

## Repo Layout

```text
must-gather-operator/
├── main.go                          # Entrypoint: scheme, manager, metrics server, leader election
├── api/v1/                          # GA MustGather types (storage version)
├── api/v1alpha1/                    # Deprecated MustGather, plus tech-preview MustGatherPolicy
├── controllers/mustgather/
│   ├── mustgather_controller.go     # Single reconciler: Job lifecycle, cleanup, validation
│   ├── template.go                  # Job spec builder: gather + upload containers, volumes, env
│   ├── predicates.go                # Event filters: generation/finalizer changes, Job status changes
│   ├── validation.go                # SFTP pre-flight check: SSH dial, proxy tunneling, retry
│   ├── constant.go                  # Constants: env var names, default image var, validation types, retry count
│   ├── mustgather_controller_test.go
│   └── template_test.go
├── config/config.go                 # Operator name, OLM skip-range toggle
├── pkg/
│   ├── localmetrics/localmetrics.go # Two Prometheus counters (total, errors)
│   ├── k8sutil/k8sutil.go          # Operator namespace detection (Downward API or env var)
│   ├── mustgatherutil/             # Directory naming, obfuscation, Go archive and upload
│   └── sftptransport/              # Shared SFTP transport for preflight and upload
├── build/bin/
│   ├── upload                       # Shell: compress + SFTP upload with proxy support
│   └── https-proxy-connect-util     # Shell: socat-based HTTPS CONNECT proxy tunneling
├── deploy/                          # Deployment, RBAC, CRD, sample PVC
├── bundle/manifests/tech-preview/   # OLM bundle (CSV, CRD)
├── examples/                        # 14 example MustGather CRs
├── test/e2e/                        # Ginkgo E2E tests
├── version/version.go               # Operator version (0.1.1), SDK version (1.21.0)
├── Makefile                         # Thin wrapper → boilerplate/generated-includes.mk
└── boilerplate/                     # openshift/golang-osd-operator convention (build, lint, CI)
```

## Framework

| Dependency | Version | Purpose |
|---|---|---|
| controller-runtime | v0.25.3 | Controller manager, reconciler, client, predicates |
| operator-sdk | 1.21.0 | Project scaffolding (version marker only) |
| operator-utils (redhat-cop) | v1.3.8 | `ReconcilerBase`: `ManageError`, `ManageSuccess`, `CreateResourceIfNotExists`, `DeleteResourcesIfExist` |
| operator-custom-metrics | v0.5.1 | OSD metrics server on port 8080 |
| operator-lib | v0.19.0 | Leader election (`leader.Become`), proxy env reading |

## Single Controller Design

There is exactly **one controller** (`MustGatherReconciler`) managing the full lifecycle. It uses controller-runtime (not library-go).

### Startup (`main.go:84-91 init`, `120-134 manager`, `183-192 controller registration`)

```text
Scheme: clientgoscheme + config/v1 + image/v1 + operator.openshift.io/v1 + operator.openshift.io/v1alpha1
Manager: leader election via operator-lib + controller-runtime flag
Metrics: built-in metrics DISABLED (BindAddress: "0"), custom OSD metrics on :8080
```

### Watches (`mustgather_controller.go:381-391`)

| Resource | Predicate | Purpose |
|---|---|---|
| `MustGather` (primary) | `resourceGenerationOrFinalizerChangedPredicate` | Only reconcile on spec or finalizer changes, ignore status-only |
| `Job` (owned) | `isStateUpdated` | Only on Update when `Job.Status` changed (deep equal). Create/Delete/Generic suppressed |
| `ConfigMap` (owned, conditional) | `isNameEquals(trustedCAConfigMap)` | Filters to named ConfigMap only. Create/Delete/Generic admitted for the named ConfigMap |

**Predicate rules**: Always attach a predicate via `builder.WithPredicates(...)` when adding a new `Owns()` or `Watches()`. Use `reflect.DeepEqual` on the specific sub-field that matters, not the entire object.

### Reconciliation Flow

```text
Reconcile(req)
  │
  ├─ Fetch MustGather CR (NotFound → done)
  │
  ├─ DeletionTimestamp set?
  │   YES → cleanupMustGatherResources() (unless RetainResources)
  │        → remove finalizer → Update CR → done
  │
  ├─ Missing finalizer? → add it → Update CR → done (requeue via update event)
  │
  ├─ SA guard: reject operator's own SA in operator namespace → validation failure
  │
  ├─ Trusted CA ConfigMap → ensureTrustedCAConfigMap() (copy to CR namespace)
  │
  ├─ Lookup Job (same name as CR)
  │   │
  │   ├─ NotFound → CREATE PATH:
  │   │   ├─ Build Job template (getJobFromInstance)
  │   │   ├─ Validate ServiceAccount exists
  │   │   ├─ Validate SFTP secret (username/password fields, connectivity test)
  │   │   ├─ CreateResourceIfNotExists(Job)
  │   │   └─ MetricMustGatherTotal.Inc()
  │   │
  │   └─ Found → STATUS PATH:
  │       ├─ Active > 0     → log "still running", update status
  │       ├─ Succeeded > 0  → handleJobCompletion("Completed")
  │       └─ Failed > backoffLimit → MetricMustGatherErrors.Inc()
  │                                → handleJobCompletion("Failed")
  │
  └─ ManageSuccess() → set ReconcileSuccess condition
```

### Cleanup (Event-Driven, NOT Timer-Based)

`cleanupMustGatherResources()` runs on **job completion** (success or failure) and **CR deletion** (via finalizer). There is no scheduled garbage collection timer.

Cleanup steps:
1. Verify Job has ownerReference matching MustGather UID (skip if not owned)
2. List and delete pods with label `controller-uid=<Job.UID>`
3. Delete the Job
4. Remove trusted CA ConfigMap ownerReference (delete ConfigMap if last owner)

Skipped entirely when `retainResourcesOnCompletion: true`.

## Job Template (`template.go`)

### Job Container Architecture

```text
Job (backoffLimit: 3, restartPolicy: Never)
├── Container: "gather"
│   ├── Image: DEFAULT_MUST_GATHER_IMAGE or ImageStream-resolved
│   ├── Command: timeout-wrapped /usr/bin/gather or /usr/bin/gather_audit_logs
│   ├── Mounts: /must-gather (output), /etc/pki/tls/certs (CA, optional)
│   └── Env: MUST_GATHER_SINCE, MUST_GATHER_SINCE_TIME (optional)
│
├── Container: "upload" (when UploadTarget is configured OR obfuscation is enabled)
│   ├── Image: OPERATOR_IMAGE
│   ├── Command: wait for gather success, then must-gather-operator upload
│   ├── Mounts: /must-gather (input), /must-gather-upload (staging), /etc/pki/tls/certs (optional)
│   └── Env: username, password (SecretKeyRef), caseid, host, internal_user,
│            must_gather_output, must_gather_upload, FILENAME_PREFIX,
│            http_proxy, https_proxy, no_proxy
│
├── ShareProcessNamespace: true (upload observes the gather PID)
├── Volumes: must-gather-output (emptyDir or PVC), must-gather-upload (emptyDir),
│            trusted-ca (ConfigMap, optional)
├── Affinity: prefer infra nodes (node-role.kubernetes.io/infra, weight 1)
└── Toleration: NoSchedule on infra nodes
```

The gather wrapper uses the completion marker and PID fallback. The upload container checks the success marker before starting Go. Source-PVC Jobs invoke Go directly.

### Go upload command

The command runs optional obfuscation, finalizes a local tar.gz, and uploads through the shared SFTP transport. It uses `${caseid}_${FILENAME_PREFIX}.tar.gz` as the remote name and prefixes `${username}/` for internal users. The command cleans up the local archive after acknowledgements and remote close succeed.

## Trusted CA ConfigMap Replication

**NOT secret replication** — secrets are accessed directly via `SecretKeyRef` from the CR's namespace. Only trusted CA ConfigMaps are replicated:

- Source: operator namespace ConfigMap (set via `--trusted-ca-configmap` flag)
- Target: CR namespace copy with ownerReference to MustGather CR
- Multiple CRs in same namespace share one ConfigMap via multiple ownerReferences
- On CR deletion: remove ownerReference; delete ConfigMap if last owner

## Metrics

| Metric | Type | Trigger |
|---|---|---|
| `must_gather_operator_must_gather_total` | Counter | Job created successfully |
| `must_gather_operator_must_gather_errors` | Counter | Job failed (exceeded backoffLimit) |

Served via OSD custom metrics on `:8080/metrics`. Controller-runtime built-in metrics are disabled.

## SFTP Validation

Preflight opens and closes an authenticated session using the same `pkg/sftptransport` code as the uploader. The controller tests replace `sftpDialFunc`. Transport tests cover proxy routing, verified HTTPS, authentication, cancellation, and SFTP operations.

The controller forwards effective proxy values in lowercase Job variables. Configured proxy trust uses the same CR-namespace bundle through the controller API and the upload volume. The preflight dial limit and retry policy remain separate from upload. See [the upload design](../../../docs/design/upload.md) for the connection and failure contracts.

## FIPS Mode

The release and coverage builds use CGO and the `fips_enabled` tag. The
`ensure-fips` target generates the startup banner. The tag disables MD5 proxy
Digest authentication. SSH uses the SSH library's defaults in ordinary
runtime mode. When Go reports FIPS mode, `GOLANG_FIPS=1` enables Red Hat's FIPS
mode, or the Linux kernel reports FIPS mode, both SFTP callers use the restricted
SSH algorithms and disable MD5 proxy Digest authentication.

## Environment Variables

### Operator Startup (Required)

| Variable | Source | Purpose |
|---|---|---|
| `DEFAULT_MUST_GATHER_IMAGE` | Deployment env | Gather container image |
| `OPERATOR_IMAGE` | Deployment env | Upload container image (operator's own image) |
| `OPERATOR_SERVICE_ACCOUNT` | Downward API (`spec.serviceAccountName`) | Self-rejection guard |

### Operator Startup (Optional)

| Variable | Purpose |
|---|---|
| `OSDK_FORCE_RUN_MODE=local` | Skip leader election |
| `OPERATOR_NAMESPACE` | Override namespace detection |
| `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` | Forwarded to upload container |

## Generated Code (DO NOT hand-edit)

| File | Generator | Make Target |
|---|---|---|
| `api/v1/zz_generated.deepcopy.go` | controller-gen `object` | `make generate` |
| `api/v1alpha1/zz_generated.deepcopy.go` | controller-gen `object` | `make generate` |
| `api/v1/zz_generated.openapi.go` | openapi-gen | `make generate` |
| `api/v1alpha1/zz_generated.openapi.go` | openapi-gen | `make generate` |
| `deploy/crds/operator.openshift.io_mustgathers.yaml` | controller-gen `crd` | `make manifests` |
| `boilerplate/generated-includes.mk` | boilerplate update | `make boilerplate-update` |

## Error Handling Patterns

### Import Conventions

Two `errors` packages with distinct roles:
```go
import (
    goerror "errors"                    // standard library: Is, As, New
    "k8s.io/apimachinery/pkg/api/errors" // imported as `errors`: IsNotFound, IsAlreadyExists
)
```

### Sentinel Errors

Declare with `goerror.New`, wrap with `%w` as first verb, check with `goerror.Is` (never string comparison):
```go
var errImageValidation = goerror.New("image validation failed")
return nil, fmt.Errorf("%w: %v", errImageValidation, err)
```

### Reconcile Return Conventions

| Pattern | When to use |
|---------|-------------|
| `return reconcile.Result{}, nil` | CR not found (deleted), deletion complete, or terminal validation failure via `setValidationFailureStatus` |
| `return reconcile.Result{}, err` | Propagate to controller-runtime for default exponential backoff requeue |
| `return reconcile.Result{Requeue: true}, err` | Transient API errors (non-NotFound Get failures) for immediate retry |
| `return r.ManageError(ctx, instance, err)` | Infrastructure errors — sets `ReconcileError` condition, emits Warning event |
| `return r.ManageSuccess(ctx, instance)` | Successful reconciliation — sets `ReconcileSuccess` condition |

### NotFound Handling by Resource

- **Primary CR**: `(Result{}, nil)` — deleted, nothing to reconcile
- **ServiceAccount**: Terminal validation failure via `setValidationFailureStatus`
- **Secret**: User-actionable error via `ManageError`
- **Job**: Expected during first reconciliation — proceed to create
- **ConfigMap during cleanup**: Log and return nil (idempotent)

### Validation Failures (Terminal)

`setValidationFailureStatus` sets `Status=Failed`, `Completed=true`, emits `ReconcileError` condition with `Reason: "ValidationFailed"`, and returns `(Result{}, nil)` (no requeue). Validation type constants live in `constant.go`: `ValidationServiceAccount`, `ValidationSFTPCredentials`, `ValidationImageStream`.

When `Status().Update()` fails after validation, fall through to `ManageError` for retry.

### Logging Conventions

Request-scoped logger: `reqLogger := log.WithValues("Request.Namespace", ..., "Request.Name", ...)`. Use structured key-value pairs. `V(4)` for debug, `Info` for state transitions, always log before returning an error.

### Metrics Increment Rules

- `MetricMustGatherTotal`: Increment once when Job is created (not on retries/requeues)
- `MetricMustGatherErrors`: Increment once when Job's `Status.Failed > backoffLimit` (not for validation failures or transient errors)
- Never increment counters inside retry loops

## Security Considerations

### Credential Handling

Credentials reach the upload container exclusively through `SecretKeyRef` env vars — never volume-mounted files. Secret must contain non-empty `username` and `password` keys, both validated non-empty before Job creation.

### RBAC Conventions

| Role | Scope | Design |
|---|---|---|
| `must-gather-operator` ClusterRole | Operator | Least-privilege for secrets: `get`, `delete`, `create`, `list`, `watch` (no `update`) |
| `must-gather-admin` ClusterRole | Gather Jobs | Full cluster-admin (`*`) — intentional, gather needs broad read access |
| Prometheus Role | `must-gather-operator` ns | Namespace-scoped, read-only on services/endpoints/pods |

New RBAC additions must be reflected in both the deploy manifest and kubebuilder RBAC markers on the controller's `Reconcile` method.

### Container Security

- **Non-root**: Dockerfile `USER 65534:65534` (nobody)
- **Process namespace sharing**: `ShareProcessNamespace: true` allows containers to see each other's processes (upload detects gather completion via `pgrep`)
- **Volumes**: `trusted-ca` ConfigMap volume mounted `ReadOnly: true` at `/etc/pki/tls/certs`. Never mount CA bundles as read-write

### Trusted CA Bundle

Operator copies CA ConfigMap from its namespace to CR namespace with ownerReferences to the MustGather CR. Preserves labels including `config.openshift.io/inject-trusted-cabundle: "true"`. Multi-owner tracking: only deletes ConfigMap if it was the last owner.

### CRD Immutability as Security

Spec immutability via CEL prevents changes to the Secret reference name (`caseManagementAccountSecretRef.Name`) and upload target after CR creation. However, CEL freezes only the reference — the referenced Secret's data may be updated between validation and Job execution or a Job retry. The controller validates credentials before creating the Job, but `SecretKeyRef` resolves at Pod scheduling time.

## Performance Considerations

### Requeue Strategy

Do not call `ManageError` for transient errors — it writes a status condition and event on every retry, creating API server churn. Use `Requeue: true` instead. Validation failures use `setValidationFailureStatus` with no requeue (CR is immutable, retrying is pointless).

### Job Configuration Rationale

- **No resource requests/limits**: Deliberate omission — must-gather collection is memory-intensive and varies by cluster size
- **No `ActiveDeadlineSeconds`**: Timeout enforcement at shell level via `timeout %v` in gather command
- **`BackoffLimit=3`**: Controller checks `Status.Failed > backoffLimit` for terminal failure detection. Update both template and controller if changed

### Controller Manager Settings

- **Metrics**: Built-in disabled (`BindAddress: "0"`); custom OSD metrics on `:8080`
- **Leader election**: `leader.Become()` from operator-lib (not controller-runtime built-in)
- **Concurrency**: Default `MaxConcurrentReconciles=1` — appropriate since CRs are infrequent and reconciliation does network I/O

### Context Propagation

Always propagate `ctx` to client calls and `validateSFTPWithRetry`. SSH dialer uses `sshDialTimeout = 5s` independently; context controls TCP dial cancellation.

## Anti-Patterns / Warnings

1. **DO NOT** assume secret replication — secrets are referenced in-place via SecretKeyRef, not copied
2. **DO NOT** hand-edit generated files — run `make generate` / `make manifests`
3. **DO NOT** use the operator's own ServiceAccount in the CR when the CR is in the operator namespace (guard at `mustgather_controller.go:158-168`)
4. **DO NOT** expect host key verification — both validation and upload intentionally skip it (`#nosec G106`)
5. **DO NOT** set `since` and `sinceTime` together — CEL validation rejects it

## SME Review Recommended

- Implementation recipe for adding new upload target types (beyond SFTP) — the union discriminator pattern exists but no second type has been added yet
- Rationale for disabling controller-runtime built-in metrics in favor of OSD custom metrics
- Whether `StrictHostKeyChecking=no` is an accepted long-term trade-off or planned for hardening
