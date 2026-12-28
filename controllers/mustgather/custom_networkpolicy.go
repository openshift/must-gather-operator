package mustgather

import (
	"context"
	"fmt"
	"slices"

	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const customNetworkPolicyName = "must-gather-custom"

func (r *MustGatherReconciler) getCustomNetworkPolicyProfile(ctx context.Context) (*mustgatherv1alpha1.NetworkPolicyProfile, error) {
	policy := &mustgatherv1alpha1.MustGatherPolicy{}
	if err := r.mustGatherPolicyReader().Get(ctx, client.ObjectKey{Name: mustGatherPolicyName}, policy); err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read MustGatherPolicy for custom network rules: %w", err)
	}
	if policy.Spec == nil {
		return nil, nil
	}
	return policy.Spec.NetworkPolicy, nil
}

func desiredCustomNetworkPolicy(namespace string, profile *mustgatherv1alpha1.NetworkPolicyProfile) *networkingv1.NetworkPolicy {
	if profile == nil || profile.Spec == nil {
		return nil
	}
	rules := profile.Spec.DeepCopy()
	spec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{networkPolicyLabel: "default"}},
		PolicyTypes: rules.PolicyTypes,
		Ingress:     rules.Ingress,
		Egress:      rules.Egress,
	}
	if len(spec.PolicyTypes) == 0 {
		if len(spec.Ingress) > 0 {
			spec.PolicyTypes = append(spec.PolicyTypes, networkingv1.PolicyTypeIngress)
		}
		if len(spec.Egress) > 0 {
			spec.PolicyTypes = append(spec.PolicyTypes, networkingv1.PolicyTypeEgress)
		}
	}
	// Match the API server's default so a subsequent gather can reuse the stored policy.
	for _, rule := range spec.Ingress {
		defaultPortProtocols(rule.Ports)
	}
	for _, rule := range spec.Egress {
		defaultPortProtocols(rule.Ports)
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: customNetworkPolicyName, Namespace: namespace,
			Labels: map[string]string{networkPolicyManagedBy: networkPolicyManager},
		},
		Spec: spec,
	}
}

func defaultPortProtocols(ports []networkingv1.NetworkPolicyPort) {
	for i := range ports {
		if ports[i].Protocol == nil {
			protocol := corev1.ProtocolTCP
			ports[i].Protocol = &protocol
		}
	}
}

// Shared rules affect every gather in the namespace. Never replace or delete
// them while starting another Job. Report conflicting rules before starting it.
func (r *MustGatherReconciler) reconcileCustomNetworkPolicy(ctx context.Context, namespace string) error {
	profile, err := r.getCustomNetworkPolicyProfile(ctx)
	if err != nil {
		return err
	}
	desired := desiredCustomNetworkPolicy(namespace, profile)
	key := client.ObjectKey{Namespace: namespace, Name: customNetworkPolicyName}
	existing := &networkingv1.NetworkPolicy{}
	if err := r.GetClient().Get(ctx, key, existing); err != nil {
		if !errors.IsNotFound(err) {
			return fmt.Errorf("get custom network policy %s: %w", key, err)
		}
		if desired == nil {
			return nil
		}
		if err := r.GetClient().Create(ctx, desired); err != nil {
			if !errors.IsAlreadyExists(err) {
				return fmt.Errorf("create custom network policy %s: %w", key, err)
			}
			// Verify a concurrent creator's object without waiting for the cache.
			if err := r.mustGatherPolicyReader().Get(ctx, key, existing); err != nil {
				return fmt.Errorf("read concurrently created custom network policy %s: %w", key, err)
			}
		} else {
			return nil
		}
	}
	managed := existing.Labels[networkPolicyManagedBy] == networkPolicyManager && len(existing.OwnerReferences) == 0
	if desired == nil {
		if managed {
			return fmt.Errorf("custom network policy %s remains after rules were removed; review it before starting a new gather", key)
		}
		return nil
	}
	// policyTypes is a set in the cluster policy. Reordering it is a no-op.
	stored := existing.Spec
	stored.PolicyTypes = slices.Sorted(slices.Values(stored.PolicyTypes))
	slices.Sort(desired.Spec.PolicyTypes)
	if !managed || existing.DeletionTimestamp != nil || !equality.Semantic.DeepEqual(stored, desired.Spec) {
		return fmt.Errorf("custom network policy %s conflicts with the required managed policy", key)
	}
	return nil
}
