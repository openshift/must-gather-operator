package mustgather

import (
	"context"
	"errors"
	"testing"

	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func customPolicyFixture() *mustgatherv1alpha1.MustGatherPolicy {
	policy := allowSFTPHosts(defaultSFTPHost)
	policy.Spec.NetworkPolicy = &mustgatherv1alpha1.NetworkPolicyProfile{Spec: &mustgatherv1alpha1.NetworkPolicyRules{
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{networkPolicyPort(corev1.ProtocolTCP, 22)}}},
	}}
	return policy
}

func TestDesiredCustomNetworkPolicy(t *testing.T) {
	profile := customPolicyFixture().Spec.NetworkPolicy
	got := desiredCustomNetworkPolicy("support", profile)
	if got.Namespace != "support" || got.Name != "must-gather-custom" || got.Labels[networkPolicyManagedBy] != networkPolicyManager {
		t.Fatalf("unexpected metadata: %#v", got.ObjectMeta)
	}
	want := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"must-gather.openshift.io/network-policy": "default"}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(22))}}}},
	}
	if !equality.Semantic.DeepEqual(got.Spec, want) {
		t.Fatalf("got %#v, want %#v", got.Spec, want)
	}
}

func TestCustomNetworkPolicyPeersAndDefaults(t *testing.T) {
	profile := customPolicyFixture().Spec.NetworkPolicy
	rules := profile.Spec
	rules.PolicyTypes = nil
	rules.Egress[0].Ports[0].Protocol = nil
	rules.Egress[0].To = []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "collector"}}}}
	rules.Ingress = []networkingv1.NetworkPolicyIngressRule{{
		From:  []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "support"}}}},
		Ports: []networkingv1.NetworkPolicyPort{networkPolicyPort(corev1.ProtocolUDP, 53)},
	}}
	original := rules.DeepCopy()
	got := desiredCustomNetworkPolicy("ns", profile)
	want := rules.DeepCopy()
	want.Egress[0].Ports[0].Protocol = ptr.To(corev1.ProtocolTCP)
	if !equality.Semantic.DeepEqual(got.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}) ||
		!equality.Semantic.DeepEqual(got.Spec.Ingress, want.Ingress) || !equality.Semantic.DeepEqual(got.Spec.Egress, want.Egress) {
		t.Fatalf("unexpected traffic rules: %#v", got.Spec)
	}
	got.Spec.Egress[0].To[0].PodSelector.MatchLabels["app"] = "changed"
	if !equality.Semantic.DeepEqual(rules, original) {
		t.Fatal("mutated the source policy")
	}
}

func TestReconcileCustomNetworkPolicy(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "operator:test")
	ctx := context.Background()
	first := networkPolicyRequest("first", "")
	first.Spec.UploadTarget = nil
	second := networkPolicyRequest("second", "")
	second.Spec.UploadTarget = nil
	third := networkPolicyRequest("third", "")
	third.Spec.UploadTarget = nil
	third.Namespace = "other"
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "gather", Namespace: "ns"}}
	otherSA := sa.DeepCopy()
	otherSA.Namespace = "other"
	r := newTestReconciler(t, []client.Object{customPolicyFixture(), first, second, third, sa, otherSA}, interceptClient{})
	var firstVersion string
	for _, mg := range []client.Object{first, second, third} {
		key := client.ObjectKeyFromObject(mg)
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		job := &batchv1.Job{}
		if err := r.GetClient().Get(ctx, key, job); err != nil {
			t.Fatal(err)
		}
		np := &networkingv1.NetworkPolicy{}
		if err := r.GetClient().Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: customNetworkPolicyName}, np); err != nil {
			t.Fatal(err)
		}
		if job.Spec.Template.Labels[networkPolicyLabel] != "default" || np.Spec.PodSelector.MatchLabels[networkPolicyLabel] != "default" {
			t.Fatal("gather selector mismatch")
		}
		if key.Namespace == "ns" {
			if firstVersion != "" && np.ResourceVersion != firstVersion {
				t.Fatal("second gather changed the shared policy")
			}
			firstVersion = np.ResourceVersion
		}
		if err := r.GetClient().Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: baselineNetworkPolicyName}, &networkingv1.NetworkPolicy{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCustomNetworkPolicyConflicts(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"foreign", "different rules", "removed profile", "concurrent create"} {
		t.Run(scenario, func(t *testing.T) {
			policy := customPolicyFixture()
			existing := desiredCustomNetworkPolicy("ns", policy.Spec.NetworkPolicy)
			interceptor := interceptClient{}
			switch scenario {
			case "foreign":
				existing.Labels = nil
			case "different rules":
				existing.Spec.Egress = nil
			case "removed profile":
				policy.Spec.NetworkPolicy = nil
			case "concurrent create":
				missed := false
				interceptor.onGet = func(_ context.Context, key client.ObjectKey, _ client.Object) error {
					if key.Name == customNetworkPolicyName && !missed {
						missed = true
						return apierrors.NewNotFound(networkingv1.Resource("networkpolicies"), key.Name)
					}
					return nil
				}
			}
			r := newTestReconciler(t, []client.Object{policy, existing}, interceptor)
			err := r.reconcileCustomNetworkPolicy(ctx, "ns")
			if (err == nil) != (scenario == "concurrent create") {
				t.Fatalf("unexpected result: %v", err)
			}
			stored := &networkingv1.NetworkPolicy{}
			if err := r.GetClient().Get(ctx, client.ObjectKeyFromObject(existing), stored); err != nil {
				t.Fatal(err)
			}
			if !equality.Semantic.DeepEqual(stored.Spec, existing.Spec) || !equality.Semantic.DeepEqual(stored.Labels, existing.Labels) {
				t.Fatal("changed an existing policy")
			}
		})
	}
}

func TestCustomNetworkPolicyDirectionOrder(t *testing.T) {
	policy := customPolicyFixture()
	rules := policy.Spec.NetworkPolicy.Spec
	rules.Ingress = []networkingv1.NetworkPolicyIngressRule{{Ports: []networkingv1.NetworkPolicyPort{networkPolicyPort(corev1.ProtocolTCP, 443)}}}
	rules.PolicyTypes = append(rules.PolicyTypes, networkingv1.PolicyTypeIngress)
	existing := desiredCustomNetworkPolicy("ns", policy.Spec.NetworkPolicy)
	rules.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
	r := newTestReconciler(t, []client.Object{policy, existing}, interceptClient{})
	if err := r.reconcileCustomNetworkPolicy(context.Background(), "ns"); err != nil {
		t.Fatal(err)
	}
}

func TestCustomNetworkPolicyOptional(t *testing.T) {
	ctx := context.Background()
	for _, objects := range [][]client.Object{nil, {allowSFTPHosts(defaultSFTPHost)}} {
		r := newTestReconciler(t, objects, interceptClient{})
		if err := r.reconcileCustomNetworkPolicy(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
		if err := r.GetClient().Get(ctx, client.ObjectKey{Name: customNetworkPolicyName, Namespace: "ns"}, &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected no custom policy, got %v", err)
		}
	}
	failure := errors.New("temporary read failure")
	r := newTestReconciler(t, nil, interceptClient{onGet: func(context.Context, client.ObjectKey, client.Object) error { return failure }})
	if err := r.reconcileCustomNetworkPolicy(ctx, "ns"); !errors.Is(err, failure) {
		t.Fatalf("lost policy read error: %v", err)
	}
}

func TestCustomNetworkPolicyWithUpload(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "operator:test")
	original := sftpDialFunc
	t.Cleanup(func() { sftpDialFunc = original })
	sftpDialFunc = func(context.Context, string, string, string) error { return nil }
	ctx := context.Background()
	objects := sftpAllowlistObjects("ns", ptr.To(defaultSFTPHost), customPolicyFixture())
	r := newTestReconciler(t, objects, interceptClient{})
	key := client.ObjectKey{Name: "example-mustgather", Namespace: "ns"}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	assertUploadHost(t, r.GetClient(), "ns", defaultSFTPHost)
	assertInheritedPolicy(t, r.GetClient(), "ns", true)
	for _, name := range []string{baselineNetworkPolicyName, customNetworkPolicyName, uploadNetworkPolicyName(key.Name)} {
		if err := r.GetClient().Get(ctx, client.ObjectKey{Name: name, Namespace: "ns"}, &networkingv1.NetworkPolicy{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCustomNetworkPolicyConflictBlocksJob(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "operator:test")
	ctx := context.Background()
	mg := networkPolicyRequest("gather", "")
	mg.Spec.UploadTarget = nil
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "gather", Namespace: mg.Namespace}}
	foreign := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: customNetworkPolicyName, Namespace: mg.Namespace}}
	r := newTestReconciler(t, []client.Object{customPolicyFixture(), mg, sa, foreign}, interceptClient{})
	key := client.ObjectKeyFromObject(mg)
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err == nil {
		t.Fatal("expected a conflict")
	}
	if err := r.GetClient().Get(ctx, key, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no Job, got %v", err)
	}
}
