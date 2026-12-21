// DO NOT REMOVE TAGS BELOW. IF ANY NEW TEST FILES ARE CREATED UNDER /osde2e, PLEASE ADD THESE TAGS TO THEM IN ORDER TO BE EXCLUDED FROM UNIT TESTS.
//go:build osde2e
// +build osde2e

package osde2etests

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1"
	"github.com/openshift/osde2e-common/pkg/clients/openshift"
	"github.com/openshift/osde2e-common/pkg/gomega/assertions"
	"github.com/openshift/osde2e-common/pkg/gomega/matchers"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = ginkgo.Describe("must-gather-operator", ginkgo.Ordered, func() {
	var (
		oc                *openshift.Client
		operator          = "must-gather-operator"
		namespace         = "openshift-" + operator
		service           = operator
		rolePrefix        = operator
		clusterRolePrefix = operator
	)

	ginkgo.BeforeEach(func(ctx context.Context) {
		log.SetLogger(ginkgo.GinkgoLogr)

		var err error
		oc, err = openshift.New(ginkgo.GinkgoLogr)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "unable to setup openshift client")
		gomega.Expect(mustgatherv1alpha1.AddToScheme(oc.GetScheme())).ShouldNot(gomega.HaveOccurred(), "failed to register mustgatherv1alpha1 scheme")
	})

	ginkgo.It("is installed", func(ctx context.Context) {
		ginkgo.By("checking the namespace exists")
		err := oc.Get(ctx, namespace, "", &corev1.Namespace{})
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "namespace %s not found", namespace)

		ginkgo.By("checking the role exists")
		var roles rbacv1.RoleList
		err = oc.WithNamespace(namespace).List(ctx, &roles)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to list roles")
		gomega.Expect(&roles).Should(matchers.ContainItemWithPrefix(rolePrefix), "unable to find roles with prefix %s", rolePrefix)

		ginkgo.By("checking the rolebinding exists")
		var rolebindings rbacv1.RoleBindingList
		err = oc.List(ctx, &rolebindings)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to list rolebindings")
		gomega.Expect(&rolebindings).Should(matchers.ContainItemWithPrefix(rolePrefix), "unable to find rolebindings with prefix %s", rolePrefix)

		ginkgo.By("checking the clusterrole exists")
		var clusterRoles rbacv1.ClusterRoleList
		err = oc.List(ctx, &clusterRoles)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to list clusterroles")
		gomega.Expect(&clusterRoles).Should(matchers.ContainItemWithPrefix(clusterRolePrefix), "unable to find cluster role with prefix %s", clusterRolePrefix)

		ginkgo.By("checking the clusterrolebinding exists")
		var clusterRoleBindings rbacv1.ClusterRoleBindingList
		err = oc.List(ctx, &clusterRoleBindings)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "unable to list clusterrolebindings")
		gomega.Expect(&clusterRoleBindings).Should(matchers.ContainItemWithPrefix(clusterRolePrefix), "unable to find clusterrolebinding with prefix %s", clusterRolePrefix)
		ginkgo.By("checking the service exists")
		err = oc.Get(ctx, service, namespace, &corev1.Service{})
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "service %s/%s not found", namespace, service)

		ginkgo.By("checking the deployment exists and is available")
		assertions.EventuallyDeployment(ctx, oc, operator, namespace).Should(matchers.BeAvailable())
	})

	ginkgo.DescribeTable("MustGather can be created", func(ctx context.Context, user, group string) {
		client, err := oc.Impersonate(user, group)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "unable to impersonate %s user in %s group", user, group)

		gomega.Expect(mustgatherv1alpha1.AddToScheme(client.GetScheme())).To(gomega.Succeed())
		mustgather := &mustgatherv1alpha1.MustGather{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "osde2e-",
				Namespace:    namespace,
			},
			Spec: mustgatherv1alpha1.MustGatherSpec{
				ServiceAccountName: "must-gather-admin",
			},
		}

		err = client.Create(ctx, mustgather)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to create mustgather as %s", group)

		gomega.Expect(mustgather.UID).NotTo(gomega.BeEmpty())

		err = client.Delete(ctx, mustgather)
		gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "failed to delete mustgather as %s", group)
	},
		ginkgo.Entry("by backplane-cluster-admin", "backplane-cluster-admin", ""),
		ginkgo.Entry("by openshift-backplane-cee", "test@redhat.com", "system:serviceaccounts:openshift-backplane-cee"),
	)

	ginkgo.PIt("can be upgraded", func(ctx context.Context) {
		ginkgo.By("forcing operator upgrade")
		err := oc.UpgradeOperator(ctx, operator, namespace)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "operator upgrade failed")
	})
})
