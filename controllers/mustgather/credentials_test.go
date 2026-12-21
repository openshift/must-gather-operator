package mustgather

import (
	"context"
	"strings"
	"testing"

	api "github.com/openshift/must-gather-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestInvalidSFTPSecret(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "img")
	for _, tc := range []struct {
		name  string
		data  map[string][]byte
		field string
	}{
		{"empty secret", nil, "username"},
		{"missing username", map[string][]byte{"password": []byte("secret-value")}, "username"},
		{"missing password", map[string][]byte{"username": []byte("secret-value")}, "password"},
		{"empty password", map[string][]byte{"username": []byte("secret-value"), "password": {}}, "password"},
		{"empty username", map[string][]byte{"username": {}, "password": []byte("secret-value")}, "username"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mg := &api.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "gather", Namespace: "ns"}, Spec: api.MustGatherSpec{
				UploadTarget: &api.UploadTargetSpec{Type: api.UploadTypeSFTP, SFTP: &api.SFTPSpec{CaseID: "12345678", CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "credentials"}}}}}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: mg.Namespace}, Data: tc.data}
			r := newTestReconciler(t, []client.Object{mg, secret}, interceptClient{})
			key := client.ObjectKeyFromObject(mg)
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := r.GetClient().Get(ctx, key, mg); err != nil {
				t.Fatal(err)
			}
			s := mg.Status
			if !s.Completed || s.Status != "Failed" || !strings.Contains(s.Reason, tc.field) || strings.Contains(s.Reason, "secret-value") || len(s.Conditions) != 1 || s.Conditions[0].Message != s.Reason {
				t.Fatalf("unexpected status %+v", s)
			}
			if err := r.GetClient().Get(ctx, key, &batchv1.Job{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected no Job, got %v", err)
			}
		})
	}
}
