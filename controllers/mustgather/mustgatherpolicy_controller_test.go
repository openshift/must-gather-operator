package mustgather

import (
	"context"
	"testing"
	"time"

	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func policyScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := managedPVCScheme(t)
	if err := storagev1.AddToScheme(s); err != nil {
		t.Fatalf("add storagev1 to scheme: %v", err)
	}
	return s
}

func newPolicyReconciler(t *testing.T, objects ...client.Object) (*MustGatherPolicyReconciler, client.Client) {
	t.Helper()
	s := policyScheme(t)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objects...).
		WithStatusSubresource(&mustgatherv1alpha1.MustGatherPolicy{}).
		Build()
	return &MustGatherPolicyReconciler{Client: cl, APIReader: cl}, cl
}

// managedClaim builds a claim as the MustGather reconciler would have left it.
func managedClaim(name, namespace, size string, options ...func(*corev1.PersistentVolumeClaim)) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				appNameLabel:          appNameMustGather,
				appManagedByLabel:     networkPolicyManager,
				policyUIDLabel:        "policy-uid",
				policyNameLabel:       mustGatherPolicyName,
				policyGenerationLabel: "3",
				mustGatherNameLabel:   "run",
			},
			Annotations: map[string]string{},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: ptr.To("thin-csi"),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
		},
	}
	for _, option := range options {
		option(pvc)
	}
	return pvc
}

func withReclaimAfter(at time.Time) func(*corev1.PersistentVolumeClaim) {
	return func(pvc *corev1.PersistentVolumeClaim) {
		pvc.Annotations[reclaimAfterAnnotation] = at.UTC().Format(time.RFC3339)
	}
}

func expandableClass(allow bool) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: "thin-csi"},
		AllowVolumeExpansion: ptr.To(allow),
	}
}

func freezeClock(t *testing.T, at time.Time) {
	t.Helper()
	original := nowFunc
	nowFunc = func() time.Time { return at }
	t.Cleanup(func() { nowFunc = original })
}

func conditionOf(t *testing.T, cl client.Client, conditionType string) *metav1.Condition {
	t.Helper()
	policy := &mustgatherv1alpha1.MustGatherPolicy{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: mustGatherPolicyName}, policy); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if policy.Status == nil {
		t.Fatal("expected the policy status to be written")
	}
	return apimeta.FindStatusCondition(policy.Status.Conditions, conditionType)
}

func TestPolicyReconcileReclaimsExpiredClaims(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	freezeClock(t, now)

	expired := managedClaim("must-gather-old", "ns", "20Gi", withReclaimAfter(now.Add(-time.Hour)))
	pending := managedClaim("must-gather-new", "ns", "20Gi", withReclaimAfter(now.Add(2*time.Hour)))
	policy := storagePolicy("20Gi", ptr.To(24*time.Hour), ptr.To("thin-csi"))

	r, cl := newPolicyReconciler(t, policy, expired, pending, expandableClass(true))

	result, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: mustGatherPolicyName},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-old"},
		&corev1.PersistentVolumeClaim{}); err == nil {
		t.Fatal("expected the expired claim to be reclaimed")
	}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-new"},
		&corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("expected the unexpired claim to be kept: %v", err)
	}
	if result.RequeueAfter <= 0 || result.RequeueAfter > 2*time.Hour {
		t.Fatalf("expected a requeue no later than the next reclaim deadline, got %v", result.RequeueAfter)
	}
}

func TestPolicyReconcileDefersReclaimWhileMounted(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	freezeClock(t, now)

	expired := managedClaim("must-gather-run", "ns", "20Gi", withReclaimAfter(now.Add(-time.Hour)))
	mounter := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gather", Namespace: "ns"},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: "must-gather-output",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: "must-gather-run",
			}},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	policy := storagePolicy("20Gi", ptr.To(24*time.Hour), ptr.To("thin-csi"))

	r, cl := newPolicyReconciler(t, policy, expired, mounter, expandableClass(true))

	result, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: mustGatherPolicyName},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"},
		&corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("expected a mounted claim to be kept: %v", err)
	}
	if result.RequeueAfter != mountedPVCRetryInterval {
		t.Fatalf("expected a short retry while mounted, got %v", result.RequeueAfter)
	}
}

func TestPolicyReconcileExpandsManagedClaims(t *testing.T) {
	freezeClock(t, time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC))

	small := managedClaim("must-gather-run", "ns", "20Gi")
	policy := storagePolicy("50Gi", nil, ptr.To("thin-csi"))
	policy.Status = &mustgatherv1alpha1.MustGatherPolicyStatus{
		ObservedStorageSizeOnSync: ptr.To(resource.MustParse("20Gi")),
	}

	r, cl := newPolicyReconciler(t, policy, small, expandableClass(true))

	if _, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: mustGatherPolicyName},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"}, pvc); err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if got := requestedStorage(pvc); got.String() != "50Gi" {
		t.Fatalf("expected the claim to request 50Gi, got %s", got.String())
	}

	requires := conditionOf(t, cl, conditionRequiresResizing)
	if requires == nil || requires.Status != metav1.ConditionTrue || requires.Reason != "SizeIncreased" {
		t.Fatalf("expected RequiresResizing=True/SizeIncreased, got %+v", requires)
	}
	completed := conditionOf(t, cl, conditionResizingCompleted)
	if completed == nil || completed.Status != metav1.ConditionFalse || completed.Reason != "ResizeInProgress" {
		t.Fatalf("expected ResizingCompleted=False/ResizeInProgress, got %+v", completed)
	}

	updated := &mustgatherv1alpha1.MustGatherPolicy{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: mustGatherPolicyName}, updated); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if updated.Status.ObservedStorageSizeOnSync == nil ||
		updated.Status.ObservedStorageSizeOnSync.String() != "20Gi" {
		t.Fatalf("expected observedStorageSizeOnSync to lag at 20Gi, got %v", updated.Status.ObservedStorageSizeOnSync)
	}
	if updated.Status.ObservedGeneration == nil || *updated.Status.ObservedGeneration != 3 {
		t.Fatalf("expected observedGeneration 3, got %v", updated.Status.ObservedGeneration)
	}
}

func TestPolicyReconcileReportsExpansionNotSupported(t *testing.T) {
	freezeClock(t, time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC))

	small := managedClaim("must-gather-run", "ns", "20Gi")
	policy := storagePolicy("50Gi", nil, ptr.To("thin-csi"))

	r, cl := newPolicyReconciler(t, policy, small, expandableClass(false))

	if _, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: mustGatherPolicyName},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"}, pvc); err != nil {
		t.Fatalf("get claim: %v", err)
	}
	if got := requestedStorage(pvc); got.String() != "20Gi" {
		t.Fatalf("expected the claim to be left alone, got %s", got.String())
	}

	requires := conditionOf(t, cl, conditionRequiresResizing)
	if requires == nil || requires.Status != metav1.ConditionFalse || requires.Reason != "ExpansionNotSupported" {
		t.Fatalf("expected RequiresResizing=False/ExpansionNotSupported, got %+v", requires)
	}
	degraded := conditionOf(t, cl, conditionDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionTrue {
		t.Fatalf("expected Degraded=True, got %+v", degraded)
	}
}

func TestPolicyReconcileReportsResizeCompleted(t *testing.T) {
	freezeClock(t, time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC))

	converged := managedClaim("must-gather-run", "ns", "50Gi")
	policy := storagePolicy("50Gi", nil, ptr.To("thin-csi"))
	policy.Status = &mustgatherv1alpha1.MustGatherPolicyStatus{
		ObservedStorageSizeOnSync: ptr.To(resource.MustParse("20Gi")),
	}

	r, cl := newPolicyReconciler(t, policy, converged, expandableClass(true))

	if _, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: mustGatherPolicyName},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	completed := conditionOf(t, cl, conditionResizingCompleted)
	if completed == nil || completed.Status != metav1.ConditionTrue || completed.Reason != "ResizeSucceeded" {
		t.Fatalf("expected ResizingCompleted=True/ResizeSucceeded, got %+v", completed)
	}
	requires := conditionOf(t, cl, conditionRequiresResizing)
	if requires == nil || requires.Reason != "SizeConverged" {
		t.Fatalf("expected RequiresResizing=False/SizeConverged, got %+v", requires)
	}
}

func TestPolicyReconcileWithoutManagedStorage(t *testing.T) {
	freezeClock(t, time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC))

	policy := &mustgatherv1alpha1.MustGatherPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mustGatherPolicyName, UID: "policy-uid", Generation: 1},
		Spec:       &mustgatherv1alpha1.MustGatherPolicySpec{},
	}

	r, cl := newPolicyReconciler(t, policy)

	result, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: mustGatherPolicyName},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("expected no requeue with nothing to manage, got %v", result.RequeueAfter)
	}
	if conditionOf(t, cl, conditionRequiresResizing) != nil {
		t.Fatal("expected no resize condition when the policy manages no storage")
	}
	available := conditionOf(t, cl, conditionAvailable)
	if available == nil || available.Status != metav1.ConditionTrue {
		t.Fatalf("expected Available=True, got %+v", available)
	}
}

func TestPolicyReconcileIgnoresOtherNames(t *testing.T) {
	r, _ := newPolicyReconciler(t)
	if _, err := r.Reconcile(context.TODO(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "not-cluster"},
	}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}
