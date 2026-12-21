## Locally running e2e test suite
When updating your operator it's beneficial to add e2e tests for new functionality AND ensure existing functionality is not breaking using e2e tests. 
To do this, following steps are recommended

1. Run "make e2e-binary-build"  to make sure e2e tests build 
2. Deploy your new version of operator in a test cluster
3. Run "go install github.com/onsi/ginkgo/ginkgo@latest"
4. Get kubeadmin credentials from your cluster using 

ocm get /api/clusters_mgmt/v1/clusters/(cluster-id)/credentials | jq -r .kubeconfig > /(path-to)/kubeconfig

5. Run test suite using 
 
DISABLE_JUNIT_REPORT=true KUBECONFIG=/(path-to)/kubeconfig  ./(path-to)/bin/ginkgo  --tags=osde2e -v test/e2e

## Isolated upload policy checks

Use a disposable cluster with the 4.21 candidate and both CRDs installed, no
MustGather requests and no existing MustGatherPolicy. The test temporarily sets a
cluster-wide allowlist. Do not run it concurrently with other collection tests.
With KUBECONFIG pointing to the isolated cluster, run from the repository root.

```sh
MGO_TEST_POLICY=1 go test -mod=vendor -tags osde2e -run '^TestUploadPolicy$' -count=1 -v ./test/e2e
```

The test checks 16 server-side admission cases, creates and updates the policy,
and inspects denial, Secret validation, generation tracking, the upload host,
proxy settings and gather-only Jobs. A zero-Pod quota blocks collection and
transfer in the temporary namespace. The test uses dummy credentials and
deletes its namespace and policy by UID. After an interrupted run, check for
remaining test resources. Verify actual transfer separately on a controlled
endpoint.
