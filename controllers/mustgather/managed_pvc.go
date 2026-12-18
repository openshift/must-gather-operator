/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package mustgather

import (
	"context"
	"crypto/sha256"
	goerror "errors"
	"fmt"
	"strconv"
	"time"

	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// managedPVCFieldManager owns every field the operator applies on a
	// policy-managed PersistentVolumeClaim except the reclaim stamp.
	managedPVCFieldManager = "must-gather-operator"

	// retentionFieldManager owns only the reclaim-after annotation. A separate
	// manager keeps the stamp from being pruned when the provisioning apply,
	// which does not carry it, runs again.
	retentionFieldManager = "must-gather-operator-retention"

	// policyNameLabel, policyUIDLabel and policyGenerationLabel record which
	// MustGatherPolicy a managed volume was provisioned from. The UID survives
	// a policy that is deleted and recreated under the same name.
	policyNameLabel       = "must-gather.openshift.io/policy-name"
	policyUIDLabel        = "must-gather.openshift.io/policy-uid"
	policyGenerationLabel = "must-gather.openshift.io/policy-generation"

	// mustGatherNameLabel records the MustGather a managed volume was
	// provisioned for, so the policy controller can rebuild the desired claim
	// without reading the MustGather.
	mustGatherNameLabel = "must-gather.openshift.io/must-gather-name"

	// retentionPeriodAnnotation copies the policy retentionPeriod onto the
	// claim at provisioning time. Reclaim is then computed from the claim
	// alone, including after the MustGather and the policy are gone.
	retentionPeriodAnnotation = "must-gather.openshift.io/retention-period"

	// reclaimAfterAnnotation is the RFC3339 time from which the claim may be
	// deleted. It is stamped when the run finishes or when the MustGather is
	// deleted, whichever happens first.
	reclaimAfterAnnotation = "must-gather.openshift.io/reclaim-after"

	// ValidationManagedStorage is the validation type reported when a
	// policy-managed claim cannot be provisioned.
	ValidationManagedStorage = "Managed storage"

	// managedPVCNamePrefix prefixes every claim the operator provisions.
	managedPVCNamePrefix = "must-gather-"

	// maxResourceNameLength is the DNS-1123 subdomain limit for object names.
	maxResourceNameLength = 253
)

// errUnmanagedPVC is returned when a claim with the managed name exists but
// was not provisioned by this operator for this MustGather.
var errUnmanagedPVC = goerror.New("persistent volume claim is not managed by the must-gather operator")

// nowFunc is the clock used for retention stamps. Tests replace it.
var nowFunc = time.Now

// managedPVCName is the claim name provisioned for a MustGather. Names longer
// than the DNS-1123 subdomain limit collapse to a hash of the MustGather name,
// which cannot collide with a literal name because of the "h-" infix.
func managedPVCName(mustGatherName string) string {
	name := managedPVCNamePrefix + mustGatherName
	if len(name) <= maxResourceNameLength {
		return name
	}
	sum := sha256.Sum256([]byte(mustGatherName))
	return fmt.Sprintf("%sh-%x", managedPVCNamePrefix, sum)
}

// policyManagedStorage returns the managed volume configuration a policy
// declares, or nil when the policy declares none.
func policyManagedStorage(policy *mustgatherv1alpha1.MustGatherPolicy) *mustgatherv1alpha1.ManagedPersistentVolumeConfig {
	if policy == nil || policy.Spec == nil || policy.Spec.Storage == nil {
		return nil
	}
	if policy.Spec.Storage.Type != mustgatherv1alpha1.StorageTypePersistentVolume {
		return nil
	}
	return &policy.Spec.Storage.PersistentVolume
}

// resolveStorage returns the storage the Job must mount and whether the
// operator has to provision it.
//
// Merge order follows the policy enhancement: a storage set on the MustGather
// always wins, the policy default applies only when the run leaves storage
// unset, and an ephemeral volume is the fallback. A run that only obfuscates
// an existing bundle gathers nothing, so it is never given a managed volume.
func resolveStorage(instance *mustgatherv1.MustGather, policy *mustgatherv1alpha1.MustGatherPolicy) (storage *mustgatherv1.Storage, managed bool) {
	if instance.Spec.Storage != nil {
		return instance.Spec.Storage, false
	}
	if hasObfuscateSource(instance.Spec.Obfuscate) {
		return nil, false
	}
	if policyManagedStorage(policy) == nil {
		return nil, false
	}
	return &mustgatherv1.Storage{
		Type: mustgatherv1.StorageTypePersistentVolume,
		PersistentVolume: mustgatherv1.PersistentVolumeConfig{
			Claim: mustgatherv1.PersistentVolumeClaimReference{Name: managedPVCName(instance.Name)},
		},
	}, true
}

// managedPVCApplyConfiguration builds the desired state of a managed claim.
// Both the MustGather reconciler and the policy reconciler apply this same
// shape under managedPVCFieldManager, so a resize made by one is not reverted
// by the other.
//
// name is the claim name and mustGatherIdentity the label-safe form of the
// MustGather name, so the policy reconciler can re-apply a claim it found by
// selector without resolving the MustGather it belongs to.
//
// requested is the capacity already requested on an existing claim, or the
// zero quantity when none exists. A claim is never asked to shrink: CSI does
// not support it and the apply would be rejected.
func managedPVCApplyConfiguration(
	namespace string,
	name string,
	mustGatherIdentity string,
	policy *mustgatherv1alpha1.MustGatherPolicy,
	requested resource.Quantity,
) *corev1ac.PersistentVolumeClaimApplyConfiguration {
	config := policyManagedStorage(policy)
	if config == nil {
		return nil
	}

	size := config.Size.DeepCopy()
	if requested.Cmp(size) > 0 {
		size = requested.DeepCopy()
	}

	labels := map[string]string{
		appNameLabel:          appNameMustGather,
		appManagedByLabel:     networkPolicyManager,
		policyNameLabel:       policy.GetName(),
		policyUIDLabel:        string(policy.GetUID()),
		policyGenerationLabel: strconv.FormatInt(policy.GetGeneration(), 10),
		mustGatherNameLabel:   mustGatherIdentity,
	}

	annotations := map[string]string{}
	if config.RetentionPeriod != nil {
		annotations[retentionPeriodAnnotation] = config.RetentionPeriod.Duration.String()
	}

	spec := corev1ac.PersistentVolumeClaimSpec().
		WithAccessModes(corev1.ReadWriteOnce).
		WithResources(corev1ac.VolumeResourceRequirements().
			WithRequests(corev1.ResourceList{corev1.ResourceStorage: size}))
	if config.StorageClassName != nil {
		spec = spec.WithStorageClassName(*config.StorageClassName)
	}

	return corev1ac.PersistentVolumeClaim(name, namespace).
		WithLabels(labels).
		WithAnnotations(annotations).
		WithSpec(spec)
}

// isManagedPVC reports whether a claim was provisioned by this operator.
func isManagedPVC(pvc *corev1.PersistentVolumeClaim) bool {
	if pvc == nil {
		return false
	}
	labels := pvc.GetLabels()
	return labels[appManagedByLabel] == networkPolicyManager && labels[policyUIDLabel] != ""
}

// requestedStorage returns the capacity a claim currently requests.
func requestedStorage(pvc *corev1.PersistentVolumeClaim) resource.Quantity {
	if pvc == nil {
		return resource.Quantity{}
	}
	if q, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		return q
	}
	return resource.Quantity{}
}

// ensureManagedPVC provisions the claim a policy-managed run collects into.
//
// The claim carries no ownerReference to the MustGather: retention has to
// outlive the run, and ownerReference garbage collection is immediate. It is
// reclaimed from the reclaim-after stamp instead.
//
// A claim that already exists under the managed name but was not provisioned
// by this operator is never adopted or overwritten; the run fails instead.
func (r *MustGatherReconciler) ensureManagedPVC(
	ctx context.Context,
	instance *mustgatherv1.MustGather,
	policy *mustgatherv1alpha1.MustGatherPolicy,
) error {
	name := managedPVCName(instance.Name)

	existing := &corev1.PersistentVolumeClaim{}
	err := r.GetClient().Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: name}, existing)
	switch {
	case err == nil:
		if !isManagedPVC(existing) {
			return fmt.Errorf("%w: %q already exists in namespace %q", errUnmanagedPVC, name, instance.Namespace)
		}
	case errors.IsNotFound(err):
		existing = nil
	default:
		return fmt.Errorf("failed to look up managed persistent volume claim %q: %w", name, err)
	}

	desired := managedPVCApplyConfiguration(
		instance.Namespace, name, networkPolicyIdentity(instance.Name), policy, requestedStorage(existing))
	if desired == nil {
		return nil
	}

	if err := r.GetClient().Apply(ctx, desired,
		client.FieldOwner(managedPVCFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply managed persistent volume claim %q: %w", name, err)
	}
	return nil
}

// stampReclaimAfter records when the managed claim for this MustGather may be
// deleted. It is a no-op when the claim has no retention period, when it is
// already stamped, or when there is no managed claim at all.
//
// It runs both when the run finishes and when the MustGather is deleted, so a
// MustGather removed before its run completes still leaves a volume that is
// reclaimed rather than kept forever.
func (r *MustGatherReconciler) stampReclaimAfter(ctx context.Context, instance *mustgatherv1.MustGather) error {
	name := managedPVCName(instance.Name)

	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.GetClient().Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: name}, pvc); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to look up managed persistent volume claim %q: %w", name, err)
	}
	if !isManagedPVC(pvc) {
		return nil
	}
	if pvc.Annotations[reclaimAfterAnnotation] != "" {
		return nil
	}
	period, ok := retentionPeriodOf(pvc)
	if !ok {
		return nil
	}

	stamp := corev1ac.PersistentVolumeClaim(name, instance.Namespace).
		WithAnnotations(map[string]string{
			reclaimAfterAnnotation: nowFunc().UTC().Add(period).Format(time.RFC3339),
		})
	if err := r.GetClient().Apply(ctx, stamp,
		client.FieldOwner(retentionFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to stamp reclaim time on persistent volume claim %q: %w", name, err)
	}
	return nil
}

// retentionPeriodOf reads the retention period copied onto a managed claim.
// An absent or unparsable value means the claim is kept until an
// administrator deletes it.
func retentionPeriodOf(pvc *corev1.PersistentVolumeClaim) (time.Duration, bool) {
	value := pvc.GetAnnotations()[retentionPeriodAnnotation]
	if value == "" {
		return 0, false
	}
	period, err := time.ParseDuration(value)
	if err != nil || period < 0 {
		return 0, false
	}
	return period, true
}

// reclaimTimeOf reads the time from which a managed claim may be deleted.
func reclaimTimeOf(pvc *corev1.PersistentVolumeClaim) (time.Time, bool) {
	value := pvc.GetAnnotations()[reclaimAfterAnnotation]
	if value == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return at, true
}
