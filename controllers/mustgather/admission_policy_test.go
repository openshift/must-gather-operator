package mustgather

import (
	"context"
	"strings"
	"testing"

	"github.com/redhat-cop/operator-utils/pkg/util"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

func newAdmissionPolicyReconciler(t *testing.T, objects []client.Object) *MustGatherReconciler {
	t.Helper()

	s := runtime.NewScheme()
	if err := admissionregistrationv1.AddToScheme(s); err != nil {
		t.Fatalf("add admissionregistrationv1 to scheme: %v", err)
	}

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
	return &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
	}
}

func TestBlockMustGatherRestrictedNamespacesPolicy(t *testing.T) {
	vap := blockMustGatherRestrictedNamespacesPolicy()

	if vap.Name != "block-mustgather-restricted-namespaces" {
		t.Fatalf("expected policy name %q, got %q", "block-mustgather-restricted-namespaces", vap.Name)
	}

	if vap.Spec.FailurePolicy == nil || *vap.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatal("expected failurePolicy to be Fail")
	}

	if vap.Spec.MatchConstraints == nil {
		t.Fatal("expected matchConstraints to be set")
	}
	if len(vap.Spec.MatchConstraints.ResourceRules) != 1 {
		t.Fatalf("expected 1 resourceRule, got %d", len(vap.Spec.MatchConstraints.ResourceRules))
	}

	rule := vap.Spec.MatchConstraints.ResourceRules[0]
	if len(rule.Operations) != 1 || rule.Operations[0] != admissionregistrationv1.Create {
		t.Fatalf("expected single CREATE operation, got %v", rule.Operations)
	}
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "operator.openshift.io" {
		t.Fatalf("expected apiGroup operator.openshift.io, got %v", rule.APIGroups)
	}
	expectedVersions := []string{"v1alpha1", "v1"}
	if len(rule.APIVersions) != len(expectedVersions) {
		t.Fatalf("expected apiVersions %v, got %v", expectedVersions, rule.APIVersions)
	}
	for i, v := range expectedVersions {
		if rule.APIVersions[i] != v {
			t.Fatalf("expected apiVersions[%d] = %q, got %q", i, v, rule.APIVersions[i])
		}
	}
	if len(rule.Resources) != 1 || rule.Resources[0] != "mustgathers" {
		t.Fatalf("expected resource mustgathers, got %v", rule.Resources)
	}

	if len(vap.Spec.Validations) != 6 {
		t.Fatalf("expected 6 validations, got %d", len(vap.Spec.Validations))
	}

	expectedExpressions := []string{
		"object.metadata.namespace != 'openshift'",
		"!object.metadata.namespace.startsWith('openshift-')",
		"object.metadata.namespace != 'kube'",
		"!object.metadata.namespace.startsWith('kube-')",
		"object.metadata.namespace != 'hypershift'",
		"!object.metadata.namespace.startsWith('hypershift-')",
	}
	for i, expected := range expectedExpressions {
		if vap.Spec.Validations[i].Expression != expected {
			t.Errorf("validation[%d]: expected expression %q, got %q", i, expected, vap.Spec.Validations[i].Expression)
		}
	}
}

func TestBlockMustGatherRestrictedNamespacesPolicyBinding(t *testing.T) {
	binding := blockMustGatherRestrictedNamespacesPolicyBinding()

	if binding.Name != "block-mustgather-restricted-namespaces" {
		t.Fatalf("expected binding name %q, got %q", "block-mustgather-restricted-namespaces", binding.Name)
	}
	if binding.Spec.PolicyName != "block-mustgather-restricted-namespaces" {
		t.Fatalf("expected policyName %q, got %q", "block-mustgather-restricted-namespaces", binding.Spec.PolicyName)
	}
	if len(binding.Spec.ValidationActions) != 1 || binding.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		t.Fatalf("expected single Deny validationAction, got %v", binding.Spec.ValidationActions)
	}
}

func TestEnsureVAP(t *testing.T) {
	tests := []struct {
		name      string
		objects   []client.Object
		postCheck func(t *testing.T, cl client.Client)
	}{
		{
			name:    "creates when missing",
			objects: nil,
			postCheck: func(t *testing.T, cl client.Client) {
				vap := &admissionregistrationv1.ValidatingAdmissionPolicy{}
				if err := cl.Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, vap); err != nil {
					t.Fatalf("expected VAP to be created, got: %v", err)
				}
				if len(vap.Spec.Validations) != 6 {
					t.Fatalf("expected 6 validations, got %d", len(vap.Spec.Validations))
				}
			},
		},
		{
			name: "updates when spec differs",
			objects: []client.Object{
				&admissionregistrationv1.ValidatingAdmissionPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: blockMustGatherRestrictedNamespacesPolicyName},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
						Validations: []admissionregistrationv1.Validation{
							{Expression: "true", Message: "placeholder"},
						},
					},
				},
			},
			postCheck: func(t *testing.T, cl client.Client) {
				vap := &admissionregistrationv1.ValidatingAdmissionPolicy{}
				if err := cl.Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, vap); err != nil {
					t.Fatalf("expected VAP to exist: %v", err)
				}
				if len(vap.Spec.Validations) != 6 {
					t.Fatalf("expected spec to be updated to 6 validations, got %d", len(vap.Spec.Validations))
				}
			},
		},
		{
			name: "no-op when unchanged",
			objects: func() []client.Object {
				return []client.Object{blockMustGatherRestrictedNamespacesPolicy()}
			}(),
			postCheck: func(t *testing.T, cl client.Client) {
				vap := &admissionregistrationv1.ValidatingAdmissionPolicy{}
				if err := cl.Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, vap); err != nil {
					t.Fatalf("expected VAP to exist: %v", err)
				}
				if len(vap.Spec.Validations) != 6 {
					t.Fatalf("expected 6 validations, got %d", len(vap.Spec.Validations))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newAdmissionPolicyReconciler(t, tt.objects)
			err := r.ensureVAP(context.TODO(), r.GetClient(), r.GetClient(), logf.Log, blockMustGatherRestrictedNamespacesPolicy())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tt.postCheck(t, r.GetClient())
		})
	}
}

func TestEnsureVAPBinding(t *testing.T) {
	tests := []struct {
		name      string
		objects   []client.Object
		postCheck func(t *testing.T, cl client.Client)
	}{
		{
			name:    "creates when missing",
			objects: nil,
			postCheck: func(t *testing.T, cl client.Client) {
				binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				if err := cl.Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, binding); err != nil {
					t.Fatalf("expected binding to be created, got: %v", err)
				}
				if binding.Spec.PolicyName != blockMustGatherRestrictedNamespacesPolicyName {
					t.Fatalf("expected policyName %q, got %q", blockMustGatherRestrictedNamespacesPolicyName, binding.Spec.PolicyName)
				}
			},
		},
		{
			name: "updates when spec differs",
			objects: []client.Object{
				&admissionregistrationv1.ValidatingAdmissionPolicyBinding{
					ObjectMeta: metav1.ObjectMeta{Name: blockMustGatherRestrictedNamespacesPolicyName},
					Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
						PolicyName:        "wrong-policy",
						ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn},
					},
				},
			},
			postCheck: func(t *testing.T, cl client.Client) {
				binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				if err := cl.Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, binding); err != nil {
					t.Fatalf("expected binding to exist: %v", err)
				}
				if binding.Spec.PolicyName != blockMustGatherRestrictedNamespacesPolicyName {
					t.Fatalf("expected policyName to be updated, got %q", binding.Spec.PolicyName)
				}
				if len(binding.Spec.ValidationActions) != 1 || binding.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
					t.Fatalf("expected Deny action, got %v", binding.Spec.ValidationActions)
				}
			},
		},
		{
			name: "no-op when unchanged",
			objects: func() []client.Object {
				return []client.Object{blockMustGatherRestrictedNamespacesPolicyBinding()}
			}(),
			postCheck: func(t *testing.T, cl client.Client) {
				binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
				if err := cl.Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, binding); err != nil {
					t.Fatalf("expected binding to exist: %v", err)
				}
				if binding.Spec.PolicyName != blockMustGatherRestrictedNamespacesPolicyName {
					t.Fatalf("expected policyName %q, got %q", blockMustGatherRestrictedNamespacesPolicyName, binding.Spec.PolicyName)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newAdmissionPolicyReconciler(t, tt.objects)
			err := r.ensureVAPBinding(context.TODO(), r.GetClient(), r.GetClient(), logf.Log, blockMustGatherRestrictedNamespacesPolicyBinding())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tt.postCheck(t, r.GetClient())
		})
	}
}

func TestProtectManagedBaselineNetworkPolicy(t *testing.T) {
	vap := protectManagedBaselineNetworkPolicy()
	if vap.Name != protectManagedBaselineNetworkPolicyName {
		t.Fatalf("expected policy name %q, got %q", protectManagedBaselineNetworkPolicyName, vap.Name)
	}
	if vap.Spec.FailurePolicy == nil || *vap.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Fatal("expected failurePolicy to be Fail")
	}
	if vap.Spec.MatchConstraints == nil || len(vap.Spec.MatchConstraints.ResourceRules) != 1 {
		t.Fatal("expected one resourceRule")
	}
	rule := vap.Spec.MatchConstraints.ResourceRules[0]
	if len(rule.ResourceNames) != 1 || rule.ResourceNames[0] != baselineNetworkPolicyName {
		t.Fatalf("expected resourceNames [%q], got %v", baselineNetworkPolicyName, rule.ResourceNames)
	}
	if len(rule.Operations) != 1 || rule.Operations[0] != admissionregistrationv1.Update {
		t.Fatalf("expected single UPDATE operation, got %v", rule.Operations)
	}
	if containsOperation(rule.Operations, admissionregistrationv1.Delete) || containsOperation(rule.Operations, admissionregistrationv1.Create) {
		t.Fatalf("DELETE and CREATE must not be matched, got %v", rule.Operations)
	}
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "networking.k8s.io" {
		t.Fatalf("expected apiGroup networking.k8s.io, got %v", rule.APIGroups)
	}
	if len(rule.APIVersions) != 1 || rule.APIVersions[0] != "v1" {
		t.Fatalf("expected apiVersion v1, got %v", rule.APIVersions)
	}
	if len(rule.Resources) != 1 || rule.Resources[0] != "networkpolicies" {
		t.Fatalf("expected resource networkpolicies, got %v", rule.Resources)
	}
	if len(vap.Spec.MatchConditions) != 0 {
		t.Fatalf("UPDATE-only policy must not use matchConditions, got %#v", vap.Spec.MatchConditions)
	}
	if len(vap.Spec.Validations) != 1 {
		t.Fatalf("expected 1 validation, got %d", len(vap.Spec.Validations))
	}
	expr := vap.Spec.Validations[0].Expression
	if !strings.Contains(expr, "oldObject.metadata.labels") {
		t.Fatalf("expression must use oldObject labels, got %q", expr)
	}
	if !strings.Contains(expr, networkPolicyManagedBy) || !strings.Contains(expr, networkPolicyManager) {
		t.Fatalf("expression %q should mention %q and %q", expr, networkPolicyManagedBy, networkPolicyManager)
	}
	if strings.Contains(vap.Spec.Validations[0].Message, "deleted") {
		t.Fatalf("message should not mention deletion, got %q", vap.Spec.Validations[0].Message)
	}

	binding := protectManagedBaselineNetworkPolicyBinding()
	if binding.Name != protectManagedBaselineNetworkPolicyName {
		t.Fatalf("expected binding name %q, got %q", protectManagedBaselineNetworkPolicyName, binding.Name)
	}
	if binding.Spec.PolicyName != protectManagedBaselineNetworkPolicyName {
		t.Fatalf("expected policyName %q, got %q", protectManagedBaselineNetworkPolicyName, binding.Spec.PolicyName)
	}
	if len(binding.Spec.ValidationActions) != 1 || binding.Spec.ValidationActions[0] != admissionregistrationv1.Deny {
		t.Fatalf("expected Deny, got %v", binding.Spec.ValidationActions)
	}
}

func containsOperation(ops []admissionregistrationv1.OperationType, want admissionregistrationv1.OperationType) bool {
	for _, op := range ops {
		if op == want {
			return true
		}
	}
	return false
}

func TestEnsureAdmissionPolicyCreatesBoth(t *testing.T) {
	r := newAdmissionPolicyReconciler(t, nil)
	r.OperatorNamespace = "openshift-must-gather-operator"
	r.OperatorServiceAccountName = "must-gather-operator"
	if err := r.ensureAdmissionPolicy(context.TODO(), r.GetClient(), r.GetClient()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, name := range []string{blockMustGatherRestrictedNamespacesPolicyName, protectManagedBaselineNetworkPolicyName} {
		if err := r.GetClient().Get(context.TODO(), client.ObjectKey{Name: name}, &admissionregistrationv1.ValidatingAdmissionPolicy{}); err != nil {
			t.Fatalf("expected VAP %q: %v", name, err)
		}
		if err := r.GetClient().Get(context.TODO(), client.ObjectKey{Name: name}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}); err != nil {
			t.Fatalf("expected binding %q: %v", name, err)
		}
	}
	restricted := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := r.GetClient().Get(context.TODO(), client.ObjectKey{Name: blockMustGatherRestrictedNamespacesPolicyName}, restricted); err != nil {
		t.Fatal(err)
	}
	if len(restricted.Spec.Validations) != 6 {
		t.Fatalf("restricted-namespaces VAP regressions: expected 6 validations, got %d", len(restricted.Spec.Validations))
	}
	protected := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := r.GetClient().Get(context.TODO(), client.ObjectKey{Name: protectManagedBaselineNetworkPolicyName}, protected); err != nil {
		t.Fatal(err)
	}
	if protected.Spec.MatchConstraints == nil || len(protected.Spec.MatchConstraints.ResourceRules) != 1 {
		t.Fatal("expected one resourceRule on the applied baseline VAP")
	}
	ops := protected.Spec.MatchConstraints.ResourceRules[0].Operations
	if !containsOperation(ops, admissionregistrationv1.Update) {
		t.Fatalf("applied baseline VAP must match UPDATE, got %v", ops)
	}
	if containsOperation(ops, admissionregistrationv1.Delete) {
		t.Fatalf("applied baseline VAP must not match DELETE, got %v", ops)
	}
	if len(protected.Spec.MatchConditions) != 0 {
		t.Fatalf("applied baseline VAP must not use matchConditions, got %d", len(protected.Spec.MatchConditions))
	}
}

func TestEnsureAdmissionPolicyUpgradesBaselineVAP(t *testing.T) {
	failurePolicy := admissionregistrationv1.Fail
	stale := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: protectManagedBaselineNetworkPolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failurePolicy,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					{
						ResourceNames: []string{baselineNetworkPolicyName},
						RuleWithOperations: admissionregistrationv1.RuleWithOperations{
							Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update, admissionregistrationv1.Delete},
							Rule: admissionregistrationv1.Rule{
								APIGroups:   []string{"networking.k8s.io"},
								APIVersions: []string{"v1"},
								Resources:   []string{"networkpolicies"},
							},
						},
					},
				},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "true",
				Message:    "stale",
			}},
		},
	}
	r := newAdmissionPolicyReconciler(t, []client.Object{stale})
	r.OperatorNamespace = "openshift-must-gather-operator"
	r.OperatorServiceAccountName = "must-gather-operator"
	if err := r.ensureAdmissionPolicy(context.TODO(), r.GetClient(), r.GetClient()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	updated := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := r.GetClient().Get(context.TODO(), client.ObjectKey{Name: protectManagedBaselineNetworkPolicyName}, updated); err != nil {
		t.Fatal(err)
	}
	ops := updated.Spec.MatchConstraints.ResourceRules[0].Operations
	if !containsOperation(ops, admissionregistrationv1.Update) {
		t.Fatalf("upgrade must keep UPDATE, got %v", ops)
	}
	if containsOperation(ops, admissionregistrationv1.Delete) {
		t.Fatalf("upgrade must drop DELETE, got %v", ops)
	}
	if len(updated.Spec.MatchConditions) != 0 {
		t.Fatalf("upgrade must drop matchConditions, got %d", len(updated.Spec.MatchConditions))
	}
}
