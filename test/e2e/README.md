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

Deploy the candidate operator with the same candidate image set in
`OPERATOR_IMAGE` for its upload Jobs. The retaining SFTP tests require
a default StorageClass for the source-PVC case. The regular suite skips
these two cases when `SFTP_VERIFIER_IMAGE` is unset.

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

Run the two retaining SFTP cases with the digest-pinned image.

```bash
SFTP_VERIFIER_IMAGE="$verifier_repository@$(cat "$verifier_source/image.digest")" \
KUBECONFIG=/path/to/kubeconfig \
  go test -timeout 1h -count=1 -v -p 1 -tags e2e ./test/e2e \
  -ginkgo.v -ginkgo.label-filter=SFTPArtifact
```

The focused command requires a digest-pinned image. Set
`SFTP_VERIFIER_REQUIRED=true` to require the image in a full
`make test-e2e` run. On proxied clusters, ensure `NO_PROXY`
covers the fixture Service's `.svc` hostname.

The first case checks that the gather gate invokes Go and the retained
archive contains the successful Pod's marker after a rejected write.
The second checks direct Go invocation, a read-only source PVC, and
the exact cleaned member at the internal-user path after retry. The
verifier logs the archive's byte count and SHA-256 along with the image
reference, server path, and Job and upload Pod UIDs. The live
case-management cases check the acknowledged upload from the successful
Pod and completion of the owning Job and MustGather because the endpoint
can consume uploaded artifacts immediately.
