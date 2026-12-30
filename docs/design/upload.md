# Design: SFTP validation and upload

**Modules**: `controllers/mustgather/validation.go`, `pkg/mustgatherutil/upload.go`, `pkg/sftptransport/`

## Preconditions

- Upload runs only when the Job template added the upload container (`uploadTarget` or obfuscation).
- When `uploadTarget` is SFTP, its Secret keys `username` and `password` are non-empty. The controller tests connectivity before creating the Job.
- If a `MustGatherPolicy/cluster` object exists, the effective SFTP host must be permitted by `spec.uploadTargets` before dial (see [mustgather-policy.md](mustgather-policy.md)). A missing policy object or an unserved CRD leaves the host unconstrained.
- Gather Jobs require the success marker before they execute `must-gather-operator upload`. A completion marker or disappearance of the observed gather PID stops the wait. Source-PVC Jobs invoke Go directly and mount their input read-only. [Job template](job-template.md)
- Proxy env vars, if any, are the operator's `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`, forwarded as lowercase `http_proxy` / `https_proxy` / `no_proxy` on the container.

## Invariants

- The controller and uploader use the same Go SFTP transport. Both honor proxy exclusions, verified HTTPS CONNECT, and Basic or policy-permitted Digest authentication. Preflight reads configured trust from the effective ConfigMap. The uploader reads the mounted bundle with `--trusted-ca-bundle`. System roots apply when a bundle is unconfigured.
- All Jobs with configured trust wait for an injection-managed bundle to become available. An unusable configured bundle fails pre-Job validation. SFTP preflight and upload use the effective bundle in the MustGather namespace.
- The configured target defaults to `sftp.access.redhat.com`. Both callers preserve the existing SSH host-key policy (`InsecureIgnoreHostKey`).
- Preflight retries at most `MaxSFTPValidationRetries` (3) and only on deadline or network timeout. Cancellation stops preflight without a terminal status. Credentials stay out of command lines and logs, and CR failures retain their sanitized status.
- The command invokes obfuscation as a child process and saves its output to the workspace and cleaned archive tree. Obfuscation-only with all SFTP credentials absent finishes locally.
- The local tar.gz is finalized before upload. Every byte must be acknowledged and the remote file must close successfully before the command reports success and deletes the local archive. A transfer failure retains the finalized archive for the lifetime of the workspace.
- Source reads that fail after an entry header is written produce a warning and zero padding for the unread bytes, matching GNU tar. Cancellation, archive writes, and finalization errors abort the archive.
- Internal Red Hat users prefix the remote path with `${username}/`; external users do not.
- Controller tests replace `sftpDialFunc`. Transport tests use the internal connector’s dial and SSH handshake functions to exercise setup and cleanup.
- The Job network policy uses the same target normalization and proxy environment settings as the Go transport. It grants the configured SFTP port (default 22) and nonempty HTTP/HTTPS proxy ports (scheme defaults 3128/3129). It deduplicates ports and permits the configured proxy ports even when there is no SFTP target or `NO_PROXY` bypasses a proxy.

## Rationale

- Pre-flight SFTP checks were chosen instead of failing only after a long gather: bad credentials or an unreachable host should fail the CR before cluster-wide collection starts.
- Skipping host-key verification matches the managed endpoint's key rotation. Compensating controls: encrypted SSH, CEL-frozen host/secret *names*, and credential checks before Job create. Restore verification if Red Hat publishes a stable host key.
- Sanitized status errors avoid leaking proxy URLs, usernames, or dial details into `oc get mustgather -o yaml`.
- A shared connection policy keeps the proxy and trust rules consistent between preflight and upload. Separate local archive creation allows failures to be inspected while the workspace exists.

## Upgrade guidance

Older operator versions copied only ConfigMap `data` across namespaces. When the source stored the bundle in `binaryData`, an existing copy can lack `ca-bundle.crt`. Before upgrading, inspect each effective static ConfigMap named by `--trusted-ca-configmap` in MustGather namespaces. If its bundle is missing, have the cluster administrator add the verified PEM to `data.ca-bundle.crt` or `binaryData.ca-bundle.crt`. Submit a new MustGather if the previous request already completed with a failure. Injection-managed ConfigMaps get their bundle through CA injection.

## Trade-offs

- Disabled host-key checks leave a residual risk on the SFTP connection. The HTTPS proxy verifies its certificate and hostname separately.
- Preflight retains the five-second TCP dial limit and existing retry policy. Upload follows the command context and uses bounded concurrent writes.
- The Job network policy limits TCP ports. The host allowlist checks the configured SFTP destination separately. Image availability, proxy trust, and transfer behavior require verification on a configured cluster.
