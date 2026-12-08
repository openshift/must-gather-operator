## Locally running e2e test suite
When updating your operator it's beneficial to add e2e tests for new functionality AND ensure existing functionality is not breaking using e2e tests. 
To do this, following steps are recommended:

1. Deploy your new version of operator in a test cluster
2. Get kubeadmin credentials from your cluster using:

```bash
ocm get /api/clusters_mgmt/v1/clusters/(cluster-id)/credentials | jq -r .kubeconfig > /path/to/kubeconfig
```

3. Run test suite using:

```bash
KUBECONFIG=/path/to/kubeconfig make test-e2e
```

Or to disable JUnit reports:

```bash
DISABLE_JUNIT_REPORT=true KUBECONFIG=/path/to/kubeconfig make test-e2e
```

## Verify the Go uploader on OpenShift

Deploy the digest-pinned candidate operator image and set the same
reference in `OPERATOR_IMAGE` for its upload Jobs. The retaining SFTP tests require
a default StorageClass for the source-PVC case. The regular suite skips
these cases when `SFTP_VERIFIER_IMAGE` is unset.

Build the test-only fixture and verifier from the reviewed source revision.
Use a registry the test cluster can pull from. [Verifier PR #462](https://github.com/openshift/must-gather-operator/pull/462)

```bash
verifier_source=$(mktemp -d)
verifier_repository=registry.example.com/test/sftp-verifier
git -C "$verifier_source" init -q
git -C "$verifier_source" fetch --depth=1 \
  https://github.com/openshift/must-gather-operator.git efac9da9fbc0903fc5145a2a0d1586c647ac7be1
git -C "$verifier_source" checkout --detach FETCH_HEAD
podman build \
  --from registry.ci.openshift.org/openshift/release:rhel-9-release-golang-1.26-openshift-5.0 \
  -f "$verifier_source/images/ci/Dockerfile.sftp-verifier" \
  -t "$verifier_repository:mg396" "$verifier_source"
podman push --digestfile "$verifier_source/image.digest" "$verifier_repository:mg396"
```

Run the retaining SFTP cases with pinned verifier and upload images.

```bash
SFTP_VERIFIER_IMAGE="$verifier_repository@$(cat "$verifier_source/image.digest")" \
SFTP_EXPECTED_UPLOAD_IMAGE='registry.example.com/test/must-gather-operator@sha256:<candidate-digest>' \
KUBECONFIG=/path/to/kubeconfig \
  go test -timeout 1h -count=1 -v -p 1 -tags e2e ./test/e2e \
  -ginkgo.v -ginkgo.label-filter=SFTPArtifact
```

The focused command requires both digest-pinned image references. Set
`SFTP_VERIFIER_REQUIRED=true` to require them in a full
`make test-e2e` run. On proxied clusters, check that the running
operator's effective `NO_PROXY` covers the fixture Service's `.svc`
hostname. If needed, add `.svc` to the existing exclusions in the
operator Deployment configuration and wait for the operator rollout.
The controller uses its own environment for preflight and passes the
same exclusion settings to the upload Job.

The retry fixture rejects the first remote file open. The gather case
checks that the gather gate invokes Go and the retained archive contains
the successful Pod's marker. The source-PVC case checks direct Go
invocation, a read-only source mount, and the exact cleaned member at
the internal-user path. The stale case acknowledges the upload and
retains an earlier marker, which the verifier must reject.

The test logs the verifier and successful upload container image
references and runtime image IDs, the server path, and the Job and upload
Pod UIDs. The verifier logs the byte count and SHA-256 for each verified
archive. The live case-management cases check the acknowledged upload
from the successful Pod and completion of the owning Job and MustGather
because the endpoint can consume uploaded artifacts immediately.
