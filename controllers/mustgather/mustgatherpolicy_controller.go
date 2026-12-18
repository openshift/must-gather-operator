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
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// PolicyControllerName identifies the MustGatherPolicy reconciler.
	PolicyControllerName = "mustgatherpolicy-controller"

	// Condition types reported on MustGatherPolicy.status.
	conditionAvailable         = "Available"
	conditionProgressing       = "Progressing"
	conditionDegraded          = "Degraded"
	conditionRequiresResizing  = "RequiresResizing"
	conditionResizingCompleted = "ResizingCompleted"

	// policyResyncInterval is how often the reconciler revisits a policy that
	// manages volumes. Volumes are provisioned by the MustGather reconciler
	// and expire on a wall clock, so neither event reaches this controller;
	// the resync is what makes reclaim and expansion converge.
	policyResyncInterval = 10 * time.Minute

	// mountedPVCRetryInterval is how soon an expired volume that a Pod still
	// mounts is revisited.
	mountedPVCRetryInterval = time.Minute
)

// MustGatherPolicyReconciler keeps the volumes a MustGatherPolicy manages in
// line with the policy: it expands them when the requested size grows, and
// deletes them once their retention period has passed.
type MustGatherPolicyReconciler struct {
	client.Client

	// APIReader reads PersistentVolumeClaims and StorageClasses straight from
	// the API server. The manager cache is not used for them: caching every
	// claim and class on the cluster to manage a handful is not worth the
	// memory.
	APIReader client.Reader
}

var policyLog = logf.Log.WithName(PolicyControllerName)

var _ reconcile.Reconciler = &MustGatherPolicyReconciler{}

//+kubebuilder:rbac:groups=operator.openshift.io,resources=mustgatherpolicies,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.openshift.io,resources=mustgatherpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch

// Reconcile applies the policy's storage settings to the volumes it manages
// and reports the outcome on the policy status.
func (r *MustGatherPolicyReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	if request.Name != mustGatherPolicyName {
		return reconcile.Result{}, nil
	}
	reqLogger := policyLog.WithValues("Request.Name", request.Name)

	policy := &mustgatherv1alpha1.MustGatherPolicy{}
	if err := r.Get(ctx, types.NamespacedName{Name: request.Name}, policy); err != nil {
		if errors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	claims, err := r.listManagedPVCs(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}

	// Reclaim runs before expansion: there is no point expanding a volume
	// that is about to be deleted. It covers every managed volume, including
	// one provisioned from an earlier policy object, so a policy that was
	// deleted and recreated does not strand its predecessor's volumes.
	remaining, reclaimRequeue, reclaimErr := r.reclaimExpired(ctx, reqLogger, claims)
	if reclaimErr != nil {
		return reconcile.Result{}, reclaimErr
	}

	status := r.syncStorage(ctx, reqLogger, policy, remaining)
	if err := r.updateStatus(ctx, policy, status); err != nil {
		return reconcile.Result{}, err
	}

	return reconcile.Result{RequeueAfter: nextRequeue(reclaimRequeue, status)}, nil
}

// listManagedPVCs returns every claim the operator provisioned, across all
// namespaces.
func (r *MustGatherPolicyReconciler) listManagedPVCs(ctx context.Context) ([]corev1.PersistentVolumeClaim, error) {
	list := &corev1.PersistentVolumeClaimList{}
	if err := r.APIReader.List(ctx, list, client.MatchingLabels{
		appNameLabel:      appNameMustGather,
		appManagedByLabel: networkPolicyManager,
	}); err != nil {
		return nil, fmt.Errorf("failed to list managed persistent volume claims: %w", err)
	}
	managed := make([]corev1.PersistentVolumeClaim, 0, len(list.Items))
	for i := range list.Items {
		if isManagedPVC(&list.Items[i]) {
			managed = append(managed, list.Items[i])
		}
	}
	return managed, nil
}

// reclaimExpired deletes managed volumes whose reclaim time has passed and
// returns the ones that remain, plus how soon the caller should look again.
//
// A volume a Pod still mounts is left alone: deleting it would only block on
// the kubelet, and the gather Pod that holds it is normally removed moments
// later by MustGather cleanup.
func (r *MustGatherPolicyReconciler) reclaimExpired(
	ctx context.Context,
	reqLogger logr.Logger,
	claims []corev1.PersistentVolumeClaim,
) (remaining []corev1.PersistentVolumeClaim, requeueAfter time.Duration, err error) {
	now := nowFunc()
	remaining = make([]corev1.PersistentVolumeClaim, 0, len(claims))

	for i := range claims {
		pvc := claims[i]
		reclaimAt, ok := reclaimTimeOf(&pvc)
		if !ok {
			remaining = append(remaining, pvc)
			continue
		}
		if now.Before(reclaimAt) {
			remaining = append(remaining, pvc)
			requeueAfter = soonest(requeueAfter, reclaimAt.Sub(now))
			continue
		}

		mounted, mountErr := r.hasLiveMounter(ctx, &pvc)
		if mountErr != nil {
			return nil, 0, mountErr
		}
		if mounted {
			reqLogger.Info("managed volume is past its retention but still mounted; deferring reclaim",
				"namespace", pvc.Namespace, "name", pvc.Name)
			remaining = append(remaining, pvc)
			requeueAfter = soonest(requeueAfter, mountedPVCRetryInterval)
			continue
		}

		if delErr := r.Delete(ctx, &pvc, client.Preconditions{UID: ptr.To(pvc.UID)}); delErr != nil {
			if errors.IsNotFound(delErr) || errors.IsConflict(delErr) {
				continue
			}
			return nil, 0, fmt.Errorf("failed to reclaim persistent volume claim %s/%s: %w", pvc.Namespace, pvc.Name, delErr)
		}
		reqLogger.Info("reclaimed managed volume past its retention period",
			"namespace", pvc.Namespace, "name", pvc.Name)
	}
	return remaining, requeueAfter, nil
}

// hasLiveMounter reports whether a Pod that has not finished references the
// claim.
func (r *MustGatherPolicyReconciler) hasLiveMounter(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(pvc.Namespace)); err != nil {
		return false, fmt.Errorf("failed to list pods in namespace %q: %w", pvc.Namespace, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == pvc.Name {
				return true, nil
			}
		}
	}
	return false, nil
}

// storageSyncResult is what one storage reconcile observed, before it is
// written onto the policy status.
type storageSyncResult struct {
	// desired is the capacity the policy asks for, if it manages storage.
	desired *resource.Quantity
	// observed is the capacity every managed volume has actually reached.
	observed *resource.Quantity
	// progressing is true while a requested increase has not reached every volume.
	progressing bool
	// notExpandable names volumes whose StorageClass refuses expansion.
	notExpandable []string
	// failed names volumes whose expansion could not be requested.
	failed []string
}

// syncStorage requests expansion on every managed volume that is smaller than
// the policy asks for, and reports what the volumes have actually reached.
func (r *MustGatherPolicyReconciler) syncStorage(
	ctx context.Context,
	reqLogger logr.Logger,
	policy *mustgatherv1alpha1.MustGatherPolicy,
	claims []corev1.PersistentVolumeClaim,
) storageSyncResult {
	result := storageSyncResult{}
	config := policyManagedStorage(policy)
	if config == nil {
		return result
	}

	desired := config.Size.DeepCopy()
	result.desired = &desired
	observed := desired.DeepCopy()

	for i := range claims {
		pvc := claims[i]
		// Volumes from a different policy object keep their own size; this
		// policy only owns what it provisioned.
		if pvc.Labels[policyUIDLabel] != string(policy.GetUID()) {
			continue
		}

		requested := requestedStorage(&pvc)
		if requested.Cmp(desired) < 0 {
			expandable, err := r.allowsExpansion(ctx, &pvc)
			if err != nil {
				reqLogger.Error(err, "failed to resolve StorageClass for managed volume",
					"namespace", pvc.Namespace, "name", pvc.Name)
				result.failed = append(result.failed, pvc.Namespace+"/"+pvc.Name)
				observed = minQuantity(observed, requested)
				continue
			}
			if !expandable {
				result.notExpandable = append(result.notExpandable, pvc.Namespace+"/"+pvc.Name)
				observed = minQuantity(observed, requested)
				continue
			}

			apply := managedPVCApplyConfiguration(
				pvc.Namespace, pvc.Name, pvc.Labels[mustGatherNameLabel], policy, requested)
			if apply == nil {
				continue
			}
			if err := r.Apply(ctx, apply, client.FieldOwner(managedPVCFieldManager), client.ForceOwnership); err != nil {
				reqLogger.Error(err, "failed to request expansion of managed volume",
					"namespace", pvc.Namespace, "name", pvc.Name)
				result.failed = append(result.failed, pvc.Namespace+"/"+pvc.Name)
			}
			result.progressing = true
			observed = minQuantity(observed, requested)
			continue
		}

		// The request is large enough; the driver still has to grow the
		// volume and its filesystem before the capacity catches up.
		if capacity, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok && capacity.Cmp(desired) < 0 {
			result.progressing = true
			observed = minQuantity(observed, capacity)
		}
	}

	sort.Strings(result.notExpandable)
	sort.Strings(result.failed)
	result.observed = &observed
	return result
}

// allowsExpansion reports whether the StorageClass backing a claim permits
// volume expansion. A claim with no StorageClass, or one whose class is gone,
// cannot be expanded.
func (r *MustGatherPolicyReconciler) allowsExpansion(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (bool, error) {
	name := ptr.Deref(pvc.Spec.StorageClassName, "")
	if name == "" {
		return false, nil
	}
	class := &storagev1.StorageClass{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, class); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get StorageClass %q: %w", name, err)
	}
	return ptr.Deref(class.AllowVolumeExpansion, false), nil
}

// updateStatus writes observedGeneration, the capacity reached, and the
// conditions onto the policy.
//
// The status subresource is written with Update rather than a server-side
// apply: apply configurations are not generated for this CRD, and this
// controller is the only writer of the policy status.
func (r *MustGatherPolicyReconciler) updateStatus(
	ctx context.Context,
	policy *mustgatherv1alpha1.MustGatherPolicy,
	result storageSyncResult,
) error {
	updated := policy.DeepCopy()
	if updated.Status == nil {
		updated.Status = &mustgatherv1alpha1.MustGatherPolicyStatus{}
	}
	previous := policy.Status

	updated.Status.ObservedGeneration = ptr.To(policy.GetGeneration())
	generation := policy.GetGeneration()

	setCondition := func(conditionType string, status metav1.ConditionStatus, reason, message string) {
		apimeta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: generation,
		})
	}

	setCondition(conditionAvailable, metav1.ConditionTrue, "PolicyApplied",
		"The policy is in effect for new MustGather runs.")

	if result.desired == nil {
		// No managed storage: the resize conditions have nothing to report.
		updated.Status.ObservedStorageSizeOnSync = nil
		apimeta.RemoveStatusCondition(&updated.Status.Conditions, conditionRequiresResizing)
		apimeta.RemoveStatusCondition(&updated.Status.Conditions, conditionResizingCompleted)
		setCondition(conditionProgressing, metav1.ConditionFalse, "NoManagedStorage",
			"The policy does not provision storage for MustGather runs.")
		setCondition(conditionDegraded, metav1.ConditionFalse, "NoManagedStorage",
			"The policy does not provision storage for MustGather runs.")
		return r.writeStatus(ctx, policy, updated)
	}

	converged := result.observed.Cmp(*result.desired) >= 0
	resizeWasRequested := previous != nil && previous.ObservedStorageSizeOnSync != nil &&
		previous.ObservedStorageSizeOnSync.Cmp(*result.desired) < 0

	switch {
	case len(result.notExpandable) > 0:
		setCondition(conditionRequiresResizing, metav1.ConditionFalse, "ExpansionNotSupported",
			fmt.Sprintf("The StorageClass of %s does not allow volume expansion; the requested size applies to volumes provisioned for later runs.",
				strings.Join(result.notExpandable, ", ")))
	case converged:
		setCondition(conditionRequiresResizing, metav1.ConditionFalse, "SizeConverged",
			"Every managed volume has reached the requested size.")
	default:
		setCondition(conditionRequiresResizing, metav1.ConditionTrue, "SizeIncreased",
			fmt.Sprintf("Managed volumes are being expanded to %s.", result.desired.String()))
	}

	switch {
	case len(result.failed) > 0:
		setCondition(conditionResizingCompleted, metav1.ConditionFalse, "ResizeFailed",
			fmt.Sprintf("Expansion could not be requested for %s.", strings.Join(result.failed, ", ")))
	case result.progressing:
		setCondition(conditionResizingCompleted, metav1.ConditionFalse, "ResizeInProgress",
			"The storage driver is still expanding one or more managed volumes.")
	case converged && resizeWasRequested:
		setCondition(conditionResizingCompleted, metav1.ConditionTrue, "ResizeSucceeded",
			fmt.Sprintf("Every managed volume has been expanded to %s.", result.desired.String()))
	}

	degradedNames := append(append([]string{}, result.notExpandable...), result.failed...)
	if len(degradedNames) > 0 {
		setCondition(conditionDegraded, metav1.ConditionTrue, "VolumesNotConverged",
			fmt.Sprintf("%d managed volume(s) could not be updated: %s.", len(degradedNames), strings.Join(degradedNames, ", ")))
	} else {
		setCondition(conditionDegraded, metav1.ConditionFalse, "AsExpected",
			"Every managed volume matches the policy.")
	}

	if result.progressing {
		setCondition(conditionProgressing, metav1.ConditionTrue, "ExpansionInProgress",
			"Managed volumes are being updated to match the policy.")
	} else {
		setCondition(conditionProgressing, metav1.ConditionFalse, "AsExpected",
			"Managed volumes match the policy.")
	}

	updated.Status.ObservedStorageSizeOnSync = result.observed
	return r.writeStatus(ctx, policy, updated)
}

// writeStatus persists the policy status, skipping the write when nothing
// changed so a resync does not churn the API server.
func (r *MustGatherPolicyReconciler) writeStatus(ctx context.Context, policy, updated *mustgatherv1alpha1.MustGatherPolicy) error {
	if statusEqual(policy.Status, updated.Status) {
		return nil
	}
	if err := r.Status().Update(ctx, updated); err != nil {
		return fmt.Errorf("failed to update MustGatherPolicy status: %w", err)
	}
	return nil
}

// statusEqual compares the fields this controller writes, ignoring condition
// timestamps, which change on every transition only.
func statusEqual(a, b *mustgatherv1alpha1.MustGatherPolicyStatus) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !ptr.Equal(a.ObservedGeneration, b.ObservedGeneration) {
		return false
	}
	switch {
	case a.ObservedStorageSizeOnSync == nil && b.ObservedStorageSizeOnSync != nil,
		a.ObservedStorageSizeOnSync != nil && b.ObservedStorageSizeOnSync == nil:
		return false
	case a.ObservedStorageSizeOnSync != nil && a.ObservedStorageSizeOnSync.Cmp(*b.ObservedStorageSizeOnSync) != 0:
		return false
	}
	if len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason ||
			x.Message != y.Message || x.ObservedGeneration != y.ObservedGeneration {
			return false
		}
	}
	return true
}

// nextRequeue is how long to wait before revisiting the policy: the sooner of
// the next reclaim deadline and the resync.
//
// The resync runs whenever the policy manages storage, not only when it
// already has volumes. Provisioning happens in the other reconciler and
// reclaim deadlines pass on a wall clock, so without it a policy that had no
// volumes when it was last reconciled would never look again.
func nextRequeue(reclaim time.Duration, result storageSyncResult) time.Duration {
	if result.desired == nil {
		return 0
	}
	next := soonest(reclaim, policyResyncInterval)
	if result.progressing {
		next = soonest(next, mountedPVCRetryInterval)
	}
	return next
}

// soonest returns the smaller positive duration; zero means "no deadline".
func soonest(current, candidate time.Duration) time.Duration {
	if candidate <= 0 {
		return current
	}
	if current <= 0 || candidate < current {
		return candidate
	}
	return current
}

// minQuantity returns the smaller of two capacities.
func minQuantity(current, candidate resource.Quantity) resource.Quantity {
	if candidate.Cmp(current) < 0 {
		return candidate.DeepCopy()
	}
	return current
}

// SetupWithManager registers the policy reconciler.
func (r *MustGatherPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named(PolicyControllerName).
		For(&mustgatherv1alpha1.MustGatherPolicy{}, builder.WithPredicates(isClusterMustGatherPolicy())).
		Complete(r)
}

// SetupMustGatherPolicyController registers the policy reconciler when the
// MustGatherPolicy CRD is already served, and reports whether it did.
//
// Registering it unconditionally would make the manager wait on a list for a
// kind that may not exist, and fail startup when it does not. A CRD installed
// after this process starts is picked up on the next restart.
func SetupMustGatherPolicyController(mgr ctrl.Manager) (bool, error) {
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return false, fmt.Errorf("failed to create discovery client: %w", err)
	}
	served, err := mustGatherPolicyServed(discoveryClient)
	if err != nil {
		return false, fmt.Errorf("failed to check whether MustGatherPolicy is served: %w", err)
	}
	if !served {
		return false, nil
	}

	reconciler := &MustGatherPolicyReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return false, err
	}
	return true, nil
}
