package mustgather

import (
	"context"
	"strings"
	"testing"
	"time"

	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	"github.com/redhat-cop/operator-utils/pkg/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func managedPVCScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1 to scheme: %v", err)
	}
	if err := mustgatherv1.AddToScheme(s); err != nil {
		t.Fatalf("add mustgatherv1 to scheme: %v", err)
	}
	if err := mustgatherv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add mustgatherv1alpha1 to scheme: %v", err)
	}
	return s
}

func storagePolicy(size string, retention *time.Duration, storageClass *string) *mustgatherv1alpha1.MustGatherPolicy {
	config := mustgatherv1alpha1.ManagedPersistentVolumeConfig{
		Size:             resource.MustParse(size),
		StorageClassName: storageClass,
	}
	if retention != nil {
		config.RetentionPeriod = &metav1.Duration{Duration: *retention}
	}
	return &mustgatherv1alpha1.MustGatherPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       mustGatherPolicyName,
			UID:        types.UID("policy-uid"),
			Generation: 3,
		},
		Spec: &mustgatherv1alpha1.MustGatherPolicySpec{
			Storage: &mustgatherv1alpha1.PolicyStorage{
				Type:             mustgatherv1alpha1.StorageTypePersistentVolume,
				PersistentVolume: config,
			},
		},
	}
}

func TestManagedPVCName(t *testing.T) {
	if got := managedPVCName("example"); got != "must-gather-example" {
		t.Fatalf("expected must-gather-example, got %q", got)
	}

	long := strings.Repeat("a", 253)
	got := managedPVCName(long)
	if len(got) > maxResourceNameLength {
		t.Fatalf("hashed name exceeds the name limit: %d", len(got))
	}
	if !strings.HasPrefix(got, managedPVCNamePrefix+"h-") {
		t.Fatalf("expected a hashed name, got %q", got)
	}
	if got != managedPVCName(long) {
		t.Fatal("hashed name is not stable across calls")
	}
	if got == managedPVCName(long+"b") {
		t.Fatal("different MustGather names produced the same claim name")
	}
}

func TestResolveStorage(t *testing.T) {
	policy := storagePolicy("50Gi", nil, ptr.To("thin-csi"))
	userStorage := &mustgatherv1.Storage{
		Type: mustgatherv1.StorageTypePersistentVolume,
		PersistentVolume: mustgatherv1.PersistentVolumeConfig{
			Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "mine"},
		},
	}

	tests := []struct {
		name        string
		instance    *mustgatherv1.MustGather
		policy      *mustgatherv1alpha1.MustGatherPolicy
		wantClaim   string
		wantManaged bool
		wantNil     bool
	}{
		{
			name:      "user storage wins over the policy default",
			instance:  &mustgatherv1.MustGather{Spec: mustgatherv1.MustGatherSpec{Storage: userStorage}},
			policy:    policy,
			wantClaim: "mine",
		},
		{
			name:        "policy storage applies when the run sets none",
			instance:    &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "run"}},
			policy:      policy,
			wantClaim:   "must-gather-run",
			wantManaged: true,
		},
		{
			name:     "no policy leaves the run ephemeral",
			instance: &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "run"}},
			wantNil:  true,
		},
		{
			name: "obfuscate source runs are never given a managed volume",
			instance: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{Name: "run"},
				Spec: mustgatherv1.MustGatherSpec{Obfuscate: &mustgatherv1.ObfuscateConfig{
					Enabled: ptr.To(true),
					Source: &mustgatherv1.PersistentVolumeConfig{
						Claim: mustgatherv1.PersistentVolumeClaimReference{Name: "existing"},
					},
				}},
			},
			policy:  policy,
			wantNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storage, managed := resolveStorage(tt.instance, tt.policy)
			if tt.wantNil {
				if storage != nil {
					t.Fatalf("expected no storage, got %+v", storage)
				}
				if managed {
					t.Fatal("expected storage not to be operator managed")
				}
				return
			}
			if storage == nil {
				t.Fatal("expected storage")
			}
			if storage.PersistentVolume.Claim.Name != tt.wantClaim {
				t.Fatalf("expected claim %q, got %q", tt.wantClaim, storage.PersistentVolume.Claim.Name)
			}
			if managed != tt.wantManaged {
				t.Fatalf("expected managed=%v, got %v", tt.wantManaged, managed)
			}
		})
	}
}

func TestManagedPVCApplyConfigurationNeverShrinks(t *testing.T) {
	policy := storagePolicy("50Gi", nil, nil)

	apply := managedPVCApplyConfiguration("ns", "must-gather-run", "run", policy, resource.MustParse("100Gi"))
	got := (*apply.Spec.Resources.Requests)[corev1.ResourceStorage]
	if got.String() != "100Gi" {
		t.Fatalf("expected the existing larger request to be kept, got %s", got.String())
	}

	apply = managedPVCApplyConfiguration("ns", "must-gather-run", "run", policy, resource.MustParse("10Gi"))
	got = (*apply.Spec.Resources.Requests)[corev1.ResourceStorage]
	if got.String() != "50Gi" {
		t.Fatalf("expected the policy size to be requested, got %s", got.String())
	}
}

func TestManagedPVCApplyConfigurationMetadata(t *testing.T) {
	retention := 48 * time.Hour
	policy := storagePolicy("50Gi", &retention, ptr.To("thin-csi"))

	apply := managedPVCApplyConfiguration("ns", "must-gather-run", "run", policy, resource.Quantity{})

	if apply.Labels[policyUIDLabel] != "policy-uid" {
		t.Fatalf("expected the policy uid label, got %q", apply.Labels[policyUIDLabel])
	}
	if apply.Labels[policyGenerationLabel] != "3" {
		t.Fatalf("expected the policy generation label, got %q", apply.Labels[policyGenerationLabel])
	}
	if apply.Labels[mustGatherNameLabel] != "run" {
		t.Fatalf("expected the must-gather name label, got %q", apply.Labels[mustGatherNameLabel])
	}
	if apply.Annotations[retentionPeriodAnnotation] != "48h0m0s" {
		t.Fatalf("expected the retention period annotation, got %q", apply.Annotations[retentionPeriodAnnotation])
	}
	if apply.Spec.StorageClassName == nil || *apply.Spec.StorageClassName != "thin-csi" {
		t.Fatal("expected the policy StorageClass to be requested")
	}

	noRetention := managedPVCApplyConfiguration("ns", "must-gather-run", "run",
		storagePolicy("50Gi", nil, nil), resource.Quantity{})
	if _, ok := noRetention.Annotations[retentionPeriodAnnotation]; ok {
		t.Fatal("expected no retention annotation when the policy sets no retention period")
	}
	if noRetention.Spec.StorageClassName != nil {
		t.Fatal("expected no StorageClass when the policy sets none")
	}
}

func newManagedPVCReconciler(t *testing.T, objects ...client.Object) (*MustGatherReconciler, client.Client) {
	t.Helper()
	s := managedPVCScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
	return &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
	}, cl
}

func TestEnsureManagedPVCProvisions(t *testing.T) {
	retention := 24 * time.Hour
	policy := storagePolicy("20Gi", &retention, ptr.To("thin-csi"))
	instance := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "ns"}}

	r, cl := newManagedPVCReconciler(t)
	if err := r.ensureManagedPVC(context.TODO(), instance, policy); err != nil {
		t.Fatalf("ensureManagedPVC: %v", err)
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"}, pvc); err != nil {
		t.Fatalf("expected the claim to be provisioned: %v", err)
	}
	if !isManagedPVC(pvc) {
		t.Fatal("expected the claim to be marked as operator managed")
	}
	if got := requestedStorage(pvc); got.String() != "20Gi" {
		t.Fatalf("expected 20Gi requested, got %s", got.String())
	}
	if len(pvc.OwnerReferences) != 0 {
		t.Fatal("a managed claim must outlive the MustGather, so it carries no ownerReference")
	}

	// Re-applying is idempotent.
	if err := r.ensureManagedPVC(context.TODO(), instance, policy); err != nil {
		t.Fatalf("second ensureManagedPVC: %v", err)
	}
}

func TestEnsureManagedPVCRejectsUnmanagedClaim(t *testing.T) {
	policy := storagePolicy("20Gi", nil, nil)
	instance := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "ns"}}
	foreign := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "must-gather-run", Namespace: "ns"},
	}

	r, _ := newManagedPVCReconciler(t, foreign)
	err := r.ensureManagedPVC(context.TODO(), instance, policy)
	if err == nil {
		t.Fatal("expected an unmanaged claim with the managed name to be rejected")
	}
	if !strings.Contains(err.Error(), errUnmanagedPVC.Error()) {
		t.Fatalf("expected an errUnmanagedPVC error, got %v", err)
	}
}

func TestStampReclaimAfter(t *testing.T) {
	fixed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	original := nowFunc
	nowFunc = func() time.Time { return fixed }
	t.Cleanup(func() { nowFunc = original })

	instance := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "run", Namespace: "ns"}}

	managed := func(annotations map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "must-gather-run",
				Namespace:   "ns",
				Labels:      map[string]string{appManagedByLabel: networkPolicyManager, policyUIDLabel: "policy-uid"},
				Annotations: annotations,
			},
		}
	}

	t.Run("stamps from the retention period", func(t *testing.T) {
		r, cl := newManagedPVCReconciler(t, managed(map[string]string{retentionPeriodAnnotation: "24h"}))
		if err := r.stampReclaimAfter(context.TODO(), instance); err != nil {
			t.Fatalf("stampReclaimAfter: %v", err)
		}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"}, pvc); err != nil {
			t.Fatalf("get claim: %v", err)
		}
		at, ok := reclaimTimeOf(pvc)
		if !ok {
			t.Fatal("expected a reclaim time to be stamped")
		}
		if !at.Equal(fixed.Add(24 * time.Hour)) {
			t.Fatalf("expected reclaim at %v, got %v", fixed.Add(24*time.Hour), at)
		}
	})

	t.Run("keeps an existing stamp", func(t *testing.T) {
		existing := "2025-06-01T00:00:00Z"
		r, cl := newManagedPVCReconciler(t, managed(map[string]string{
			retentionPeriodAnnotation: "24h",
			reclaimAfterAnnotation:    existing,
		}))
		if err := r.stampReclaimAfter(context.TODO(), instance); err != nil {
			t.Fatalf("stampReclaimAfter: %v", err)
		}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"}, pvc); err != nil {
			t.Fatalf("get claim: %v", err)
		}
		if pvc.Annotations[reclaimAfterAnnotation] != existing {
			t.Fatalf("expected the first stamp to be kept, got %q", pvc.Annotations[reclaimAfterAnnotation])
		}
	})

	t.Run("no retention period leaves the claim unstamped", func(t *testing.T) {
		r, cl := newManagedPVCReconciler(t, managed(nil))
		if err := r.stampReclaimAfter(context.TODO(), instance); err != nil {
			t.Fatalf("stampReclaimAfter: %v", err)
		}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "must-gather-run"}, pvc); err != nil {
			t.Fatalf("get claim: %v", err)
		}
		if _, ok := reclaimTimeOf(pvc); ok {
			t.Fatal("expected no reclaim time without a retention period")
		}
	})

	t.Run("missing claim is not an error", func(t *testing.T) {
		r, _ := newManagedPVCReconciler(t)
		if err := r.stampReclaimAfter(context.TODO(), instance); err != nil {
			t.Fatalf("stampReclaimAfter: %v", err)
		}
	})
}
