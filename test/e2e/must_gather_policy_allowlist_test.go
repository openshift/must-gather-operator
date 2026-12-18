// DO NOT REMOVE TAGS BELOW. IF ANY NEW TEST FILES ARE CREATED UNDER /test/e2e, PLEASE ADD THESE TAGS TO THEM IN ORDER TO BE EXCLUDED FROM UNIT TESTS.
//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// MG-424: end-to-end coverage for the MustGatherPolicy SFTP host allowlist.
//
// The policy is a cluster-scoped singleton named "cluster", so this suite owns
// that object for its duration: it refuses to run when the cluster already has
// one (an existing object is cluster configuration, not test state) and deletes
// the object it created in AfterAll.
//
// This file is self-contained on purpose. Top-level Ginkgo containers are
// randomized, so it must not read the namespace, clients or ServiceAccount set
// up by the "MustGather resource" container in must_gather_operator_test.go.
const (
	// policyObjectName is the only permitted name of the singleton
	// (controllers/mustgather/policy_allowlist.go).
	policyObjectName = "cluster"

	// policyServiceAccountName is the ServiceAccount the MustGather CRs in this
	// suite run as. Most specs assert only on Job creation and status, but the
	// policy-deletion spec runs a real gather to completion, so BeforeAll binds
	// the read-only ClusterRole below to it.
	policyServiceAccountName = "must-gather-policy-serviceaccount"

	// policyReaderClusterRoleName is the cluster-wide read access the gather
	// container needs to collect anything. It mirrors
	// testdata/serviceaccount-clusterrole.yaml, under a name of its own so this
	// suite never shares RBAC objects with the "MustGather resource" suite.
	policyReaderClusterRoleName = "must-gather-policy-e2e-reader"

	// policySecretName holds real SFTP credentials for the specs that need the
	// request to get past credential validation and create a Job.
	policySecretName = "case-management-creds-policy-allowlist"

	// Hosts that are valid RFC 1123 names for allowedHosts but are not the
	// Red Hat case management endpoint.
	otherHostOne = "sftp.example.com"
	otherHostTwo = "sftp.internal.example.net"

	// allowlistReasonFragment is written into status.reason by
	// setValidationFailureStatus for an allowlist rejection.
	allowlistReasonFragment = "SFTP host allowlist"
)

var (
	policyClient    client.Client
	policyNS        *corev1.Namespace
	policyTestCtx   context.Context
	policyCreatedMG []client.ObjectKey
	// policySuiteReady is set once this suite owns the singleton. Cleanup nodes
	// also run for specs skipped during setup, and must not touch a
	// MustGatherPolicy this suite did not create.
	policySuiteReady bool
)

var _ = ginkgo.Describe("MustGatherPolicy SFTP host allowlist", ginkgo.Ordered, ginkgo.Label("Resource:MustGatherPolicy"), func() {

	ginkgo.BeforeAll(func() {
		policyTestCtx = context.Background()

		ginkgo.By("Creating an admin client")
		restConfig, err := config.GetConfig()
		Expect(err).NotTo(HaveOccurred(), "Failed to get admin kube config")
		policyClient, err = client.New(restConfig, client.Options{Scheme: testScheme})
		Expect(err).NotTo(HaveOccurred(), "Failed to create admin typed client")

		ginkgo.By("Verifying must-gather-operator is deployed and available")
		Eventually(func(g Gomega) {
			deployment := &appsv1.Deployment{}
			key := client.ObjectKey{Namespace: operatorNamespace, Name: operatorDeployment}
			g.Expect(policyClient.Get(policyTestCtx, key, deployment)).To(Succeed())
			g.Expect(deployment.Status.AvailableReplicas).To(BeNumerically(">", 0))
		}).WithTimeout(2 * time.Minute).Should(Succeed())

		ginkgo.By("Checking the MustGatherPolicy CRD is served")
		existing := &mustgatherv1alpha1.MustGatherPolicy{}
		err = policyClient.Get(policyTestCtx, client.ObjectKey{Name: policyObjectName}, existing)
		switch {
		case err == nil:
			ginkgo.Skip("cluster already has a MustGatherPolicy/cluster; refusing to overwrite cluster configuration")
		case apimeta.IsNoMatchError(err):
			ginkgo.Skip("MustGatherPolicy CRD is not served on this cluster")
		case !apierrors.IsNotFound(err):
			Expect(err).NotTo(HaveOccurred(), "Failed to read MustGatherPolicy/cluster")
		}

		ginkgo.By("Creating the test namespace")
		policyNS, err = loader.CreateTestNS("must-gather-policy-e2e", false)
		Expect(err).NotTo(HaveOccurred(), "Failed to create test namespace")

		ginkgo.By("Creating the ServiceAccount used by the MustGather CRs")
		sa := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      policyServiceAccountName,
				Namespace: policyNS.Name,
			},
		}
		err = policyClient.Create(policyTestCtx, sa)
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred(), "Failed to create ServiceAccount")
		}

		ginkgo.By("Granting the ServiceAccount cluster-wide read access so a gather can complete")
		createPolicyReaderRBAC()

		policySuiteReady = true
	})

	ginkgo.AfterEach(func() {
		if !policySuiteReady {
			return
		}
		for _, key := range policyCreatedMG {
			mg := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
			_ = policyClient.Delete(policyTestCtx, mg)
			Eventually(func() bool {
				err := policyClient.Get(policyTestCtx, key, &mustgatherv1.MustGather{})
				return apierrors.IsNotFound(err)
			}).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(BeTrue(),
				"MustGather %s should be deleted", key.Name)
		}
		policyCreatedMG = nil

		deleteMustGatherPolicy()
	})

	ginkgo.AfterAll(func() {
		if !policySuiteReady || policyNS == nil {
			return
		}
		deleteMustGatherPolicy()
		deletePolicyReaderRBAC()
		loader.DeleteTestingNS(policyNS.Name, func() bool { return ginkgo.CurrentSpecReport().Failed() })
	})

	ginkgo.It("should create the Job and record inheritsPolicy when sftp.access.redhat.com is in allowedHosts [Skipped:Disconnected]", func() {
		ginkgo.By("Creating a MustGatherPolicy that allows the Red Hat case management endpoint")
		policy := applyMustGatherPolicy(otherHostOne, prodHostName, otherHostTwo)
		ginkgo.GinkgoWriter.Printf("Policy generation: %d, resourceVersion: %s\n", policy.Generation, policy.ResourceVersion)

		ginkgo.By("Creating a secret with valid SFTP credentials")
		createPolicySFTPSecret()

		ginkgo.By("Creating a MustGather CR that uploads to sftp.access.redhat.com")
		name := policyMustGatherName("allowed")
		createPolicyMustGather(name, prodHostName, policySecretName)

		ginkgo.By("Waiting for the Job to be created")
		mg := waitForPolicyJob(name)

		ginkgo.By("Verifying status.inheritsPolicy records the policy that permitted the upload")
		expectInheritsPolicy(mg, policy)
	})

	ginkgo.It("should reject the MustGather and create no Job when allowedHosts omits sftp.access.redhat.com", func() {
		ginkgo.By("Creating a MustGatherPolicy that allows other hosts only")
		policy := applyMustGatherPolicy(otherHostOne, otherHostTwo)

		ginkgo.By("Creating a case management secret")
		// Credentials are never read: the allowlist is enforced before the secret
		// is fetched and before any SFTP connection is attempted, so this spec
		// needs no SFTP reachability and carries no disconnected skip.
		createPolicySecretWithCreds("dummy-user", "dummy-password")

		ginkgo.By("Creating a MustGather CR that uploads to sftp.access.redhat.com")
		name := policyMustGatherName("rejected")
		createPolicyMustGather(name, prodHostName, policySecretName)

		ginkgo.By("Waiting for the MustGather to report the allowlist rejection")
		mg := waitForPolicyRejection(name)
		ginkgo.GinkgoWriter.Printf("MustGather rejected with reason: %s\n", ptr.Deref(mg.Status.Reason, ""))

		ginkgo.By("Verifying the rejection names the host and the allowedHosts check")
		Expect(ptr.Deref(mg.Status.Reason, "")).To(ContainSubstring(prodHostName),
			"status.reason should name the rejected host")
		Expect(ptr.Deref(mg.Status.Reason, "")).To(ContainSubstring("not in allowedHosts"),
			"status.reason should say the host is not in allowedHosts")

		ginkgo.By("Verifying status.inheritsPolicy records the policy that rejected the upload")
		expectInheritsPolicy(mg, policy)

		ginkgo.By("Verifying the ReconcileError condition is set")
		cond := apimeta.FindStatusCondition(mg.Status.Conditions, "ReconcileError")
		Expect(cond).NotTo(BeNil(), "ReconcileError condition should be set on an allowlist rejection")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal("ValidationFailed"))
		Expect(cond.Message).To(ContainSubstring(allowlistReasonFragment))

		ginkgo.By("Verifying no Job is created")
		Consistently(func() bool {
			err := policyClient.Get(policyTestCtx, client.ObjectKey{Name: name, Namespace: policyNS.Name}, &batchv1.Job{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(30*time.Second).WithPolling(5*time.Second).Should(BeTrue(),
			"no Job should be created when the SFTP host is not permitted by MustGatherPolicy")
	})

	ginkgo.It("should keep the policy revision of a running request and record the newer revision on a request made after the host is removed [Skipped:Disconnected]", ginkgo.Label("Secondary"), func() {
		ginkgo.By("Creating a MustGatherPolicy that allows the Red Hat case management endpoint")
		firstPolicy := applyMustGatherPolicy(prodHostName)

		ginkgo.By("Creating a secret with valid SFTP credentials")
		createPolicySFTPSecret()

		ginkgo.By("Creating a MustGather CR while the host is still permitted")
		runningName := policyMustGatherName("before-removal")
		createPolicyMustGather(runningName, prodHostName, policySecretName)

		ginkgo.By("Waiting for the Job to be created")
		runningMG := waitForPolicyJob(runningName)
		expectInheritsPolicy(runningMG, firstPolicy)
		firstGeneration := *runningMG.Status.InheritsPolicy.ObservedGeneration

		ginkgo.By("Removing sftp.access.redhat.com from allowedHosts")
		secondPolicy := applyMustGatherPolicy(otherHostOne, otherHostTwo)
		Expect(secondPolicy.Generation).To(BeNumerically(">", firstGeneration),
			"editing allowedHosts should bump the policy generation")
		Expect(secondPolicy.ResourceVersion).NotTo(Equal(firstPolicy.ResourceVersion),
			"editing allowedHosts should change the policy resourceVersion")

		ginkgo.By("Verifying the already-running request keeps the policy revision it was admitted under")
		// The policy event re-enqueues unfinished MustGathers, but a request whose
		// Job exists takes the Job-exists path and does not re-evaluate the
		// allowlist, so its recorded revision must not move to the new generation.
		Consistently(func(g Gomega) {
			mg := &mustgatherv1.MustGather{}
			g.Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: runningName, Namespace: policyNS.Name}, mg)).To(Succeed())
			g.Expect(mg.Status).NotTo(BeNil())
			g.Expect(mg.Status.InheritsPolicy).NotTo(BeNil(), "inheritsPolicy must not be cleared by a policy edit")
			g.Expect(ptr.Deref(mg.Status.InheritsPolicy.ObservedGeneration, -1)).To(Equal(firstGeneration),
				"a request with a Job must keep the policy generation it was admitted under")
			g.Expect(mg.Status.InheritsPolicy.ResourceVersion).To(Equal(firstPolicy.ResourceVersion),
				"a request with a Job must keep the policy resourceVersion it was admitted under")
			g.Expect(ptr.Deref(mg.Status.Reason, "")).NotTo(ContainSubstring(allowlistReasonFragment),
				"a request already admitted must not be failed retroactively by the allowlist")
		}).WithTimeout(60 * time.Second).WithPolling(10 * time.Second).Should(Succeed())

		ginkgo.By("Verifying the Job of the already-running request is left in place")
		Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: runningName, Namespace: policyNS.Name}, &batchv1.Job{})).
			To(Succeed(), "the Job of an admitted request must survive the policy edit")

		ginkgo.By("Creating a new MustGather CR for the same host after the removal")
		rejectedName := policyMustGatherName("after-removal")
		createPolicyMustGather(rejectedName, prodHostName, policySecretName)

		ginkgo.By("Verifying the new request is rejected and records the newer policy revision")
		rejectedMG := waitForPolicyRejection(rejectedName)
		expectInheritsPolicy(rejectedMG, secondPolicy)
		Expect(ptr.Deref(rejectedMG.Status.InheritsPolicy.ObservedGeneration, -1)).NotTo(Equal(firstGeneration),
			"the rejected request must record the edited policy, not the revision the earlier request used")

		ginkgo.By("Verifying no Job is created for the rejected request")
		Consistently(func() bool {
			err := policyClient.Get(policyTestCtx, client.ObjectKey{Name: rejectedName, Namespace: policyNS.Name}, &batchv1.Job{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(30*time.Second).WithPolling(5*time.Second).Should(BeTrue(),
			"no Job should be created once the host is removed from allowedHosts")
	})

	ginkgo.It("should let an admitted request run to completion after the MustGatherPolicy is deleted [Skipped:Disconnected]", func() {
		ginkgo.By("Creating a MustGatherPolicy that allows the Red Hat case management endpoint")
		policy := applyMustGatherPolicy(prodHostName)

		ginkgo.By("Creating a secret with valid SFTP credentials")
		createPolicySFTPSecret()

		ginkgo.By("Creating a MustGather CR while the policy is in place")
		// No mustGatherTimeout: the gather has to reach its natural end for this
		// spec to say anything about success.
		name := policyMustGatherName("policy-deleted")
		createPolicyMustGatherWithTimeout(name, prodHostName, policySecretName, nil)

		ginkgo.By("Waiting for the Job to be created and the policy revision to be recorded")
		mg := waitForPolicyJob(name)
		expectInheritsPolicy(mg, policy)
		admittedGeneration := *mg.Status.InheritsPolicy.ObservedGeneration
		admittedResourceVersion := mg.Status.InheritsPolicy.ResourceVersion
		admittedUID := mg.Status.InheritsPolicy.UID

		ginkgo.By("Deleting the MustGatherPolicy while the gather is still running")
		Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: name, Namespace: policyNS.Name}, &batchv1.Job{})).
			To(Succeed(), "the Job must still exist when the policy is deleted")
		deleteMustGatherPolicy()

		ginkgo.By("Verifying the deletion does not retract the admission or the recorded revision")
		// Deleting the policy re-enqueues unfinished MustGathers. This request
		// has a Job, so the reconcile takes the Job-exists path: it never
		// re-reads the policy, so it must neither clear inheritsPolicy (a
		// missing policy would otherwise read as "no policy applied") nor fail
		// the request on the allowlist.
		Consistently(func(g Gomega) {
			current := &mustgatherv1.MustGather{}
			g.Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: name, Namespace: policyNS.Name}, current)).To(Succeed())
			g.Expect(current.Status).NotTo(BeNil())
			g.Expect(current.Status.InheritsPolicy).NotTo(BeNil(),
				"inheritsPolicy must not be cleared when the policy object is deleted")
			g.Expect(ptr.Deref(current.Status.InheritsPolicy.ObservedGeneration, -1)).To(Equal(admittedGeneration),
				"the recorded policy generation must survive the policy deletion")
			g.Expect(current.Status.InheritsPolicy.ResourceVersion).To(Equal(admittedResourceVersion),
				"the recorded policy resourceVersion must survive the policy deletion")
			g.Expect(current.Status.InheritsPolicy.UID).To(Equal(admittedUID),
				"the recorded policy UID must survive the policy deletion")
			g.Expect(ptr.Deref(current.Status.Reason, "")).NotTo(ContainSubstring(allowlistReasonFragment),
				"an admitted request must not be failed by the allowlist after the policy is gone")
			g.Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: name, Namespace: policyNS.Name}, &batchv1.Job{})).
				To(Succeed(), "the Job of an admitted request must survive the policy deletion")
		}).WithTimeout(60 * time.Second).WithPolling(10 * time.Second).Should(Succeed())

		ginkgo.By("Waiting for the Job to succeed")
		Eventually(func(g Gomega) {
			job := &batchv1.Job{}
			g.Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: name, Namespace: policyNS.Name}, job)).To(Succeed())
			backoffLimit := int32(0)
			if job.Spec.BackoffLimit != nil {
				backoffLimit = *job.Spec.BackoffLimit
			}
			if job.Status.Failed > backoffLimit {
				ginkgo.Fail(fmt.Sprintf("Job %s failed after the policy was deleted (failed pods: %d)", name, job.Status.Failed))
			}
			g.Expect(job.Status.Succeeded).To(BeNumerically(">", 0), "Job should succeed")
		}).WithTimeout(15 * time.Minute).WithPolling(15 * time.Second).Should(Succeed())

		ginkgo.By("Verifying the MustGather reports Completed")
		completed := &mustgatherv1.MustGather{}
		Eventually(func(g Gomega) {
			g.Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: name, Namespace: policyNS.Name}, completed)).To(Succeed())
			g.Expect(completed.Status).NotTo(BeNil())
			g.Expect(ptr.Deref(completed.Status.Completed, false)).To(BeTrue(), "MustGather should be marked completed")
			g.Expect(ptr.Deref(completed.Status.Status, "")).To(Equal("Completed"),
				"the gather must succeed even though the policy that admitted it is gone")
		}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		ginkgo.GinkgoWriter.Printf("MustGather completed after policy deletion - Status: %s, Reason: %s\n",
			ptr.Deref(completed.Status.Status, ""), ptr.Deref(completed.Status.Reason, ""))

		ginkgo.By("Verifying the completed request still names the policy it was admitted under")
		Expect(completed.Status.InheritsPolicy).NotTo(BeNil(),
			"a completed request keeps the policy revision it was admitted under")
		Expect(ptr.Deref(completed.Status.InheritsPolicy.ObservedGeneration, -1)).To(Equal(admittedGeneration))
		Expect(completed.Status.InheritsPolicy.ResourceVersion).To(Equal(admittedResourceVersion))
	})
})

// createPolicyReaderRBAC binds cluster-wide read access to the suite
// ServiceAccount so the gather container can collect cluster resources.
func createPolicyReaderRBAC() {
	clusterRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: policyReaderClusterRoleName},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"nodes", "pods", "namespaces", "services", "configmaps", "events", "persistentvolumes", "persistentvolumeclaims"},
				Verbs:     []string{"get", "list"},
			},
			{
				APIGroups: []string{"apps"},
				Resources: []string{"deployments", "daemonsets", "replicasets", "statefulsets"},
				Verbs:     []string{"get", "list"},
			},
			{
				APIGroups: []string{"batch"},
				Resources: []string{"jobs", "cronjobs"},
				Verbs:     []string{"get", "list"},
			},
		},
	}
	err := policyClient.Create(policyTestCtx, clusterRole)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred(), "Failed to create reader ClusterRole")
	}

	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policyReaderClusterRoleName},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     policyReaderClusterRoleName,
		},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      policyServiceAccountName,
			Namespace: policyNS.Name,
		}},
	}
	err = policyClient.Create(policyTestCtx, binding)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred(), "Failed to create reader ClusterRoleBinding")
	}
}

// deletePolicyReaderRBAC removes the cluster-scoped RBAC created for this suite.
func deletePolicyReaderRBAC() {
	_ = policyClient.Delete(policyTestCtx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policyReaderClusterRoleName},
	})
	_ = policyClient.Delete(policyTestCtx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: policyReaderClusterRoleName},
	})
}

// applyMustGatherPolicy creates or updates the singleton MustGatherPolicy with
// SFTP allowed and the given allowedHosts, and returns the persisted object.
func applyMustGatherPolicy(allowedHosts ...string) *mustgatherv1alpha1.MustGatherPolicy {
	spec := &mustgatherv1alpha1.MustGatherPolicySpec{
		UploadTargets: &mustgatherv1alpha1.UploadTargetPolicy{
			AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
			SFTP: &mustgatherv1alpha1.SFTPUploadTargetPolicy{
				AllowedHosts: allowedHosts,
			},
		},
	}

	existing := &mustgatherv1alpha1.MustGatherPolicy{}
	err := policyClient.Get(policyTestCtx, client.ObjectKey{Name: policyObjectName}, existing)
	switch {
	case apierrors.IsNotFound(err):
		policy := &mustgatherv1alpha1.MustGatherPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: policyObjectName},
			Spec:       spec,
		}
		Expect(policyClient.Create(policyTestCtx, policy)).To(Succeed(), "Failed to create MustGatherPolicy")
	case err == nil:
		existing.Spec = spec
		Expect(policyClient.Update(policyTestCtx, existing)).To(Succeed(), "Failed to update MustGatherPolicy")
	default:
		Expect(err).NotTo(HaveOccurred(), "Failed to read MustGatherPolicy")
	}

	persisted := &mustgatherv1alpha1.MustGatherPolicy{}
	Expect(policyClient.Get(policyTestCtx, client.ObjectKey{Name: policyObjectName}, persisted)).
		To(Succeed(), "Failed to read back MustGatherPolicy")
	return persisted
}

// deleteMustGatherPolicy removes the singleton and waits for it to be gone, so
// the next spec starts from a cluster with no policy.
func deleteMustGatherPolicy() {
	policy := &mustgatherv1alpha1.MustGatherPolicy{ObjectMeta: metav1.ObjectMeta{Name: policyObjectName}}
	err := policyClient.Delete(policyTestCtx, policy)
	if err != nil && (apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err)) {
		return
	}
	Expect(err).NotTo(HaveOccurred(), "Failed to delete MustGatherPolicy")

	Eventually(func() bool {
		getErr := policyClient.Get(policyTestCtx, client.ObjectKey{Name: policyObjectName}, &mustgatherv1alpha1.MustGatherPolicy{})
		return apierrors.IsNotFound(getErr)
	}).WithTimeout(time.Minute).WithPolling(2*time.Second).Should(BeTrue(), "MustGatherPolicy should be deleted")
}

// policyMustGatherName returns a unique CR name for this suite.
func policyMustGatherName(suffix string) string {
	return fmt.Sprintf("mg-policy-allowlist-%s-%d", suffix, time.Now().UnixNano())
}

// createPolicySFTPSecret creates the case management secret from the SFTP
// credentials the CI environment provides.
func createPolicySFTPSecret() {
	username, password, err := getCaseCreds()
	Expect(err).NotTo(HaveOccurred(), "Failed to get SFTP credentials")
	createPolicySecretWithCreds(username, password)
}

// createPolicySecretWithCreds creates (or leaves in place) the case management
// secret in the suite namespace.
func createPolicySecretWithCreds(username, password string) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      policySecretName,
			Namespace: policyNS.Name,
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"username": username,
			"password": password,
		},
	}
	err := policyClient.Create(policyTestCtx, secret)
	if apierrors.IsAlreadyExists(err) {
		Expect(policyClient.Update(policyTestCtx, secret)).To(Succeed(), "Failed to update case management secret")
		return
	}
	Expect(err).NotTo(HaveOccurred(), "Failed to create case management secret")
}

// createPolicyMustGather creates a MustGather CR with an SFTP upload target for
// the given host and registers it for cleanup.
func createPolicyMustGather(name, host, secretName string) *mustgatherv1.MustGather {
	return createPolicyMustGatherWithTimeout(name, host, secretName, ptr.To(2*time.Minute))
}

// createPolicyMustGatherWithTimeout is createPolicyMustGather with an explicit
// gather time limit. A nil timeout leaves mustGatherTimeout unset, so the
// gather runs to its natural end — needed by specs that assert on success
// rather than only on Job creation.
func createPolicyMustGatherWithTimeout(name, host, secretName string, timeout *time.Duration) *mustgatherv1.MustGather {
	mg := &mustgatherv1.MustGather{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: policyNS.Name,
			Labels:    map[string]string{"test": nonAdminLabel},
		},
		Spec: mustgatherv1.MustGatherSpec{
			ServiceAccountName:          policyServiceAccountName,
			RetainResourcesOnCompletion: ptr.To(true),
			UploadTarget: &mustgatherv1.UploadTargetSpec{
				Type: mustgatherv1.UploadTypeSFTP,
				SFTP: &mustgatherv1.SFTPSpec{
					CaseID:                         generateTestCaseID(),
					CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: secretName},
					InternalUser:                   ptr.To(false),
					Host:                           ptr.To(host),
				},
			},
		},
	}
	if timeout != nil {
		mg.Spec.MustGatherTimeout = &metav1.Duration{Duration: *timeout}
	}
	Expect(policyClient.Create(policyTestCtx, mg)).To(Succeed(), "Failed to create MustGather CR")
	policyCreatedMG = append(policyCreatedMG, client.ObjectKeyFromObject(mg))
	return mg
}

// waitForPolicyJob waits until the Job exists, failing fast if the MustGather
// is rejected instead, and returns the MustGather once its status carries the
// policy it was admitted under.
func waitForPolicyJob(name string) *mustgatherv1.MustGather {
	key := client.ObjectKey{Name: name, Namespace: policyNS.Name}
	Eventually(func(g Gomega) {
		mg := &mustgatherv1.MustGather{}
		g.Expect(policyClient.Get(policyTestCtx, key, mg)).To(Succeed())
		if mg.Status != nil && ptr.Deref(mg.Status.Status, "") == "Failed" {
			ginkgo.Fail(fmt.Sprintf("MustGather failed before Job creation: %s", ptr.Deref(mg.Status.Reason, "")))
		}
		g.Expect(policyClient.Get(policyTestCtx, key, &batchv1.Job{})).To(Succeed(), "Job should be created")
	}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

	mg := &mustgatherv1.MustGather{}
	Eventually(func(g Gomega) {
		g.Expect(policyClient.Get(policyTestCtx, key, mg)).To(Succeed())
		g.Expect(mg.Status).NotTo(BeNil(), "status should be set")
		g.Expect(mg.Status.InheritsPolicy).NotTo(BeNil(), "status.inheritsPolicy should be set when a policy applies")
	}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	return mg
}

// waitForPolicyRejection waits for the allowlist rejection to land in status
// and returns the MustGather.
func waitForPolicyRejection(name string) *mustgatherv1.MustGather {
	key := client.ObjectKey{Name: name, Namespace: policyNS.Name}
	mg := &mustgatherv1.MustGather{}
	Eventually(func(g Gomega) {
		g.Expect(policyClient.Get(policyTestCtx, key, mg)).To(Succeed())
		g.Expect(mg.Status).NotTo(BeNil(), "status should be set")
		g.Expect(ptr.Deref(mg.Status.Status, "")).To(Equal("Failed"),
			"MustGather should fail when the SFTP host is not permitted")
		g.Expect(ptr.Deref(mg.Status.Completed, false)).To(BeTrue(), "a rejected request is completed")
		g.Expect(ptr.Deref(mg.Status.Reason, "")).To(ContainSubstring(allowlistReasonFragment),
			"status.reason should name the SFTP host allowlist validation")
		g.Expect(mg.Status.InheritsPolicy).NotTo(BeNil(), "status.inheritsPolicy should record the rejecting policy")
	}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	return mg
}

// expectInheritsPolicy asserts that status.inheritsPolicy identifies the given
// policy object exactly, including the revision that was read.
func expectInheritsPolicy(mg *mustgatherv1.MustGather, policy *mustgatherv1alpha1.MustGatherPolicy) {
	Expect(mg.Status).NotTo(BeNil())
	inherited := mg.Status.InheritsPolicy
	Expect(inherited).NotTo(BeNil(), "status.inheritsPolicy should be set when a MustGatherPolicy applies")
	Expect(inherited.APIVersion).To(Equal(mustgatherv1alpha1.GroupVersion.String()))
	Expect(inherited.Kind).To(Equal("MustGatherPolicy"))
	Expect(inherited.Name).To(Equal(policyObjectName))
	Expect(inherited.UID).To(Equal(policy.UID))
	Expect(inherited.ResourceVersion).To(Equal(policy.ResourceVersion),
		"inheritsPolicy should record the policy revision the reconcile read")
	Expect(inherited.Namespace).To(BeEmpty(), "a cluster-scoped policy has no namespace")
	Expect(inherited.FieldPath).To(BeEmpty())
	Expect(inherited.ObservedGeneration).NotTo(BeNil())
	Expect(*inherited.ObservedGeneration).To(Equal(policy.Generation))
}
