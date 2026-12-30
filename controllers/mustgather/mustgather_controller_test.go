package mustgather

import (
	"context"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"
	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	mgconfig "github.com/openshift/must-gather-operator/config"
	"github.com/openshift/must-gather-operator/pkg/localmetrics"
	"github.com/openshift/must-gather-operator/pkg/sftptransport"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redhat-cop/operator-utils/pkg/util"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	//nolint:staticcheck -- code is tied to a specific controller-runtime version. See OSD-11458

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// interceptClient allows injecting failures for specific CRUD operations
type interceptClient struct {
	client.Client
	onGet    func(ctx context.Context, key client.ObjectKey, obj client.Object) error
	onList   func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
	onDelete func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
	onUpdate func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error
	onCreate func(ctx context.Context, obj client.Object, opts ...client.CreateOption) error
	status   client.StatusWriter
}

func (c interceptClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.onGet != nil {
		if err := c.onGet(ctx, key, obj); err != nil {
			return err
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
func (c interceptClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.onList != nil {
		if err := c.onList(ctx, list, opts...); err != nil {
			return err
		}
	}
	return c.Client.List(ctx, list, opts...)
}
func (c interceptClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if c.onDelete != nil {
		if err := c.onDelete(ctx, obj, opts...); err != nil {
			return err
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}
func (c interceptClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.onUpdate != nil {
		if err := c.onUpdate(ctx, obj, opts...); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}
func (c interceptClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.onCreate != nil {
		if err := c.onCreate(ctx, obj, opts...); err != nil {
			return err
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}
func (c interceptClient) Status() client.StatusWriter {
	if c.status != nil {
		return c.status
	}
	return c.Client.Status()
}

// failingStatusWriter wraps a client.StatusWriter and forces Status().Update to return an error
type failingStatusWriter struct{ client.StatusWriter }

func (w failingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return errors.New("forced status update error")
}

// mustGatherOwnerRef returns an OwnerReference suitable for a Job owned by the given MustGather.
func mustGatherOwnerRef(mg *mustgatherv1.MustGather) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "operator.openshift.io/v1",
		Kind:       "MustGather",
		Name:       mg.Name,
		UID:        mg.UID,
	}
}

func TestCleanupMustGatherResources(t *testing.T) {
	targetNamespace := "foo-bar"

	tests := []struct {
		name           string
		setupObjects   func() []client.Object
		interceptors   func() interceptClient
		expectError    bool
		postTestChecks func(t *testing.T, cl client.Client)
	}{
		{
			name: "cleanup_success_all_resources_deleted",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: targetNamespace, UID: "mg-uid-1"},
					Spec: mustgatherv1.MustGatherSpec{
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "case-management-creds"},
							},
						},
					},
				}
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "case-management-creds", Namespace: targetNamespace}}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: targetNamespace, UID: "user-123", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: targetNamespace, Labels: map[string]string{"controller-uid": string(job.UID)}}}
				return []client.Object{mg, secret, job, pod}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify job is deleted
				chkJob := &batchv1.Job{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Namespace: targetNamespace, Name: "example-mustgather"}, chkJob); getErr == nil {
					t.Fatalf("expected job to be deleted")
				}
			},
		},
		{
			name: "cleanup_job_get_error_continues_successfully",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: targetNamespace}}
				return []client.Object{mg, sa}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						if _, ok := obj.(*batchv1.Job); ok && key.Name == "mg" {
							return errors.New("failed to get job")
						}
						return nil
					},
				}
			},
			expectError:    true,
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "cleanup_pod_list_error_leaves_job_intact",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace, UID: "mg-uid-2"},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: targetNamespace, UID: "u", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onList: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*corev1.PodList); ok {
							return errors.New("failed to list pods")
						}
						return nil
					},
				}
			},
			expectError: true,
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Since cleanup failed due to pod list error, job should still exist
				chk := &batchv1.Job{}
				if e := cl.Get(context.TODO(), types.NamespacedName{Namespace: targetNamespace, Name: "mg"}, chk); e != nil {
					t.Fatalf("expected job to remain after failed cleanup, get err: %v", e)
				}
			},
		},
		{
			name: "cleanup_pod_delete_error_returns_error",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace, UID: "mg-uid-3"},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: targetNamespace, UID: "u", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: targetNamespace, Labels: map[string]string{"controller-uid": string(job.UID)}}}
				return []client.Object{mg, job, pod}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onDelete: func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*corev1.Pod); ok {
							return errors.New("failed to delete pod")
						}
						return nil
					},
				}
			},
			expectError:    true,
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "cleanup_job_not_owned_by_instance_skips_cleanup",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace, UID: "mg-uid-owner"},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
					Name: mg.Name, Namespace: targetNamespace, UID: "job-uid",
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "operator.openshift.io/v1",
						Kind:       "MustGather",
						Name:       "other-mustgather",
						UID:        "other-uid",
					}},
				}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			postTestChecks: func(t *testing.T, cl client.Client) {
				chkJob := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: targetNamespace, Name: "mg"}, chkJob); err != nil {
					t.Fatalf("expected job to remain when not owned by instance, got error: %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			s := runtime.NewScheme()
			_ = corev1.AddToScheme(s)
			if err := networkingv1.AddToScheme(s); err != nil {
				t.Fatal(err)
			}
			_ = batchv1.AddToScheme(s)
			_ = mustgatherv1.AddToScheme(s)
			_ = addMustGatherPolicyToScheme(s)

			// Setup objects and client
			objects := tt.setupObjects()
			base := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()

			// Setup interceptor if needed
			interceptor := tt.interceptors()
			var cl client.Client = base
			if interceptor.onGet != nil || interceptor.onList != nil || interceptor.onDelete != nil || interceptor.onUpdate != nil || interceptor.onCreate != nil || interceptor.status != nil {
				interceptor.Client = base
				cl = interceptor
			}

			// Create reconciler
			r := &MustGatherReconciler{
				ReconcilerBase:             util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
				DefaultMustGatherImage:     "test-must-gather-image",
				OperatorNamespace:          "foo-bar",
				OperatorServiceAccountName: mgconfig.OperatorName,
			}

			// Get the MustGather object for the test
			var mg *mustgatherv1.MustGather
			for _, obj := range objects {
				if mgObj, ok := obj.(*mustgatherv1.MustGather); ok {
					mg = mgObj
					break
				}
			}

			// Execute
			err := r.cleanupMustGatherResources(context.TODO(), logf.Log, mg)

			// Assert error expectation
			if tt.expectError && err == nil {
				t.Fatalf("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Run post-test checks
			tt.postTestChecks(t, cl)
		})
	}
}

func TestCompleteMustGather(t *testing.T) {
	const operatorNs = "must-gather-operator"

	tests := []struct {
		name           string
		setupObjects   func() []client.Object
		interceptors   func() interceptClient
		status         string
		reason         string
		expectError    bool
		postTestChecks func(t *testing.T, cl client.Client)
	}{
		{
			name:   "completed_status_with_cleanup",
			status: "Completed",
			reason: "MustGather Job pods succeeded",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, UID: "mg-uid-4"},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "uid-1", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: operatorNs, Labels: map[string]string{"controller-uid": string(job.UID)}}}
				return []client.Object{mg, job, pod}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out); err != nil {
					t.Fatalf("failed to get mustgather: %v", err)
				}
				if ptr.Deref(out.Status.Status, "") != "Completed" || !ptr.Deref(out.Status.Completed, false) || ptr.Deref(out.Status.Reason, "") != "MustGather Job pods succeeded" {
					t.Fatalf("unexpected status: %+v", out.Status)
				}
				chkJob := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, chkJob); err == nil {
					t.Fatalf("expected job to be deleted after cleanup")
				}
			},
		},
		{
			name:   "failed_status_with_cleanup",
			status: "Failed",
			reason: "MustGather Job pods failed",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, UID: "mg-uid-5"},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "uid-2", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out); err != nil {
					t.Fatalf("failed to get mustgather: %v", err)
				}
				if ptr.Deref(out.Status.Status, "") != "Failed" || !ptr.Deref(out.Status.Completed, false) || ptr.Deref(out.Status.Reason, "") != "MustGather Job pods failed" {
					t.Fatalf("unexpected status: %+v", out.Status)
				}
				chkJob := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, chkJob); err == nil {
					t.Fatalf("expected job to be deleted after cleanup")
				}
			},
		},
		{
			name:   "completed_with_retain_resources_skips_cleanup",
			status: "Completed",
			reason: "MustGather Job pods succeeded",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs},
					Spec: mustgatherv1.MustGatherSpec{
						RetainResourcesOnCompletion: ToPtr(true),
					},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "uid-3"}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out); err != nil {
					t.Fatalf("failed to get mustgather: %v", err)
				}
				if ptr.Deref(out.Status.Status, "") != "Completed" || !ptr.Deref(out.Status.Completed, false) {
					t.Fatalf("unexpected status: %+v", out.Status)
				}
				chkJob := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, chkJob); err != nil {
					t.Fatalf("expected job to remain when RetainResourcesOnCompletion is true, err: %v", err)
				}
			},
		},
		{
			name:   "failed_with_retain_resources_skips_cleanup",
			status: "Failed",
			reason: "MustGather Job pods failed",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs},
					Spec: mustgatherv1.MustGatherSpec{
						RetainResourcesOnCompletion: ToPtr(true),
					},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "uid-4"}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out); err != nil {
					t.Fatalf("failed to get mustgather: %v", err)
				}
				if ptr.Deref(out.Status.Status, "") != "Failed" || !ptr.Deref(out.Status.Completed, false) {
					t.Fatalf("unexpected status: %+v", out.Status)
				}
				chkJob := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, chkJob); err != nil {
					t.Fatalf("expected job to remain when RetainResourcesOnCompletion is true, err: %v", err)
				}
			},
		},
		{
			name:   "status_update_fails_returns_error",
			status: "Completed",
			reason: "MustGather Job pods succeeded",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				return []client.Object{mg}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					status: &failingStatusWriter{},
				}
			},
			expectError:    true,
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name:   "cleanup_fails_returns_error",
			status: "Completed",
			reason: "MustGather Job pods succeeded",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, UID: "mg-uid-6"},
					Spec:       mustgatherv1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "uid-5", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onDelete: func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*batchv1.Job); ok {
							return errors.New("failed to delete job")
						}
						return nil
					},
				}
			},
			expectError:    true,
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := runtime.NewScheme()
			_ = corev1.AddToScheme(s)
			if err := networkingv1.AddToScheme(s); err != nil {
				t.Fatal(err)
			}
			_ = batchv1.AddToScheme(s)
			_ = mustgatherv1.AddToScheme(s)
			_ = addMustGatherPolicyToScheme(s)

			objects := tt.setupObjects()
			base := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()

			interceptor := tt.interceptors()
			var cl client.Client = base
			if interceptor.onGet != nil || interceptor.onList != nil || interceptor.onDelete != nil || interceptor.onUpdate != nil || interceptor.onCreate != nil || interceptor.status != nil {
				interceptor.Client = base
				cl = interceptor
			}

			r := &MustGatherReconciler{
				ReconcilerBase:             util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
				OperatorNamespace:          operatorNs,
				OperatorServiceAccountName: mgconfig.OperatorName,
			}

			var mg *mustgatherv1.MustGather
			for _, obj := range objects {
				if mgObj, ok := obj.(*mustgatherv1.MustGather); ok {
					mg = mgObj
					break
				}
			}

			failureReason := ""
			if tt.status == "Failed" {
				failureReason = jobFailed
			}
			_, err := r.completeMustGather(context.TODO(), logf.Log, mg, failureReason, tt.reason)

			if tt.expectError && err == nil {
				t.Fatalf("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			tt.postTestChecks(t, cl)
		})
	}
}

func TestReconcile(t *testing.T) {
	const operatorNs = "must-gather-operator"

	tests := []struct {
		name           string
		setupObjects   func() []client.Object
		setupEnv       func(t *testing.T)
		interceptors   func() interceptClient
		expectError    bool
		expectResult   reconcile.Result
		postTestChecks func(t *testing.T, cl client.Client)
	}{
		{
			name: "reconcile_mustgather_not_found_returns_empty_result",
			setupObjects: func() []client.Object {
				return []client.Object{}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_mustgather_get_error_returns_error",
			setupObjects: func() []client.Object {
				return []client.Object{}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						if _, ok := obj.(*mustgatherv1.MustGather); ok {
							return errors.New("failed to get mustgather")
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_initialize_mustgather_update_succeeds",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"}}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, sa}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_initialize_mustgather_update_fails",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"}}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, sa}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onUpdate: func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*mustgatherv1.MustGather); ok {
							return errors.New("failed to update mustgather")
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_deletion_cleanup_and_finalizer_removal_success",
			setupObjects: func() []client.Object {
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: operatorNs}}
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{
						Name: "example-mustgather", Namespace: operatorNs,
						Finalizers:        []string{mustGatherFinalizer},
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "s"},
							},
						},
					},
				}
				return []client.Object{mg, secret}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				_ = cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out)
				if slices.Contains(out.GetFinalizers(), mustGatherFinalizer) {
					t.Fatalf("expected finalizer removed")
				}
			},
		},
		{
			name: "reconcile_deletion_cleanup_resources_returns_error",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{
						Name: "example-mustgather", Namespace: operatorNs,
						UID:               "mg-uid-7",
						Finalizers:        []string{mustGatherFinalizer},
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "s"},
							},
						},
					},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "user-123", OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				return []client.Object{mg, job}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onDelete: func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*batchv1.Job); ok {
							return errors.New("failed to delete job")
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_template_env_missing_returns_error",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, sa}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_not_found_no_upload_target_creates_job_successfully",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, sa}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_not_found_creates_job_successfully",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns"}}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, sa, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify job was created
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "example-mustgather"}, job); err != nil {
					t.Fatalf("expected job to be created, got error: %v", err)
				}
			},
		},
		{
			name: "reconcile_job_not_found_service_account_not_found_calls_manage_error",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "non-existent-sa",
					},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify the MustGather status was updated with error condition
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				// setValidationFailureStatus sets Status to Failed
				if ptr.Deref(out.Status.Status, "") != "Failed" {
					t.Fatalf("expected status to be Failed, got %s", ptr.Deref(out.Status.Status, ""))
				}
				expectedReason := "Service Account validation failed"
				if !strings.Contains(ptr.Deref(out.Status.Reason, ""), expectedReason) {
					t.Fatalf("expected reason to contain %q, got %q", expectedReason, ptr.Deref(out.Status.Reason, ""))
				}
			},
		},
		{
			name: "reconcile_operator_service_account_rejected",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: mgconfig.OperatorName,
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: mgconfig.OperatorName, Namespace: operatorNs}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, sa, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				if ptr.Deref(out.Status.Status, "") != "Failed" {
					t.Fatalf("expected status to be Failed, got %s", ptr.Deref(out.Status.Status, ""))
				}
				if !ptr.Deref(out.Status.Completed, false) {
					t.Fatalf("expected Completed to be true")
				}
				if !strings.Contains(ptr.Deref(out.Status.Reason, ""), "operator's own service account cannot be used") {
					t.Fatalf("expected reason to mention operator SA restriction, got %q", ptr.Deref(out.Status.Reason, ""))
				}
				// Verify ReconcileError condition is set
				var foundCondition bool
				for _, cond := range out.Status.Conditions {
					if cond.Type == "ReconcileError" {
						foundCondition = true
						if cond.Status != metav1.ConditionTrue {
							t.Fatalf("expected ReconcileError condition status to be True, got %s", cond.Status)
						}
						if cond.Reason != "PreflightValidationFailed" {
							t.Fatalf("expected ReconcileError condition reason to be PreflightValidationFailed, got %s", cond.Reason)
						}
						if !strings.Contains(cond.Message, "operator's own service account cannot be used") {
							t.Fatalf("expected ReconcileError condition message to mention operator SA restriction, got %q", cond.Message)
						}
						break
					}
				}
				if !foundCondition {
					t.Fatalf("expected ReconcileError condition to be set")
				}
				// Verify no job was created
				job := &batchv1.Job{}
				err := cl.Get(context.TODO(), types.NamespacedName{Namespace: operatorNs, Name: "example-mustgather"}, job)
				if err == nil {
					t.Fatalf("expected no job to be created when operator service account is used")
				}
			},
		},
		{
			name: "reconcile_operator_sa_name_allowed_in_different_namespace",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "other-ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: mgconfig.OperatorName,
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "must-gather-operator", Namespace: "other-ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, sa, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "other-ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				if ptr.Deref(out.Status.Status, "") == "Failed" && strings.Contains(ptr.Deref(out.Status.Reason, ""), "operator's own service account cannot be used") {
					t.Fatalf("CR in a different namespace should not be rejected for using the operator SA name, but got: %q", ptr.Deref(out.Status.Reason, ""))
				}
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "other-ns"}, job); err != nil {
					t.Fatalf("expected Job to be created for MustGather in non-operator namespace, but got: %v", err)
				}
			},
		},
		{
			name: "reconcile_job_not_found_service_account_get_error_returns_requeue",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				return []client.Object{mg}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						// Return a non-NotFound error when getting service account
						if _, ok := obj.(*corev1.ServiceAccount); ok && key.Name == "default" && key.Namespace == "ns" {
							return errors.New("API server error - failed to get service account")
						}
						return nil
					},
				}
			},
			expectError:  true,
			expectResult: reconcile.Result{Requeue: true},
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify job was not created due to error
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "example-mustgather"}, job); err == nil {
					t.Fatalf("expected job to not be created when service account get fails")
				}
			},
		},
		{
			name: "reconcile_job_not_found_user_secret_not_found_calls_manage_error",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "sec"},
							},
						},
					},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, cv, sa}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  true,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify the MustGather status was updated with error condition
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				// ManageError should have set ReconciliationStatus to "Error"
				if len(out.Status.Conditions) == 0 {
					t.Fatalf("expected error condition to be set on mustgather status")
				}
			},
		},
		{
			name: "reconcile_job_not_found_user_secret_get_error_returns_requeue",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "sec"},
							},
						},
					},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, cv, sa}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						// Return a non-NotFound error when getting user secret
						if _, ok := obj.(*corev1.Secret); ok && key.Namespace == "ns" && key.Name == "sec" {
							return errors.New("API server error - failed to get user secret")
						}
						return nil
					},
				}
			},
			expectError:  true,
			expectResult: reconcile.Result{Requeue: true},
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify job was not created due to error
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "example-mustgather"}, job); err == nil {
					t.Fatalf("expected job to not be created when secret get fails")
				}
			},
		},
		{
			name: "reconcile_job_active_updates_status_running",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: "ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"}}
				job.Status.Active = 1
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, userSecret, cv, job, sa}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_succeeded_retain_resources_no_cleanup",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName:          "default",
						RetainResourcesOnCompletion: ToPtr(true),
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: operatorNs}}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs}}
				job.Status.Succeeded = 1
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, cv, job}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				chk := &batchv1.Job{}
				if e := cl.Get(context.TODO(), types.NamespacedName{Namespace: operatorNs, Name: "example-mustgather"}, chk); e != nil {
					t.Fatalf("expected job to remain, err: %v", e)
				}
			},
		},
		{
			name: "reconcile_job_failed_cleanup_error_returns_error",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, UID: "mg-uid-8", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "sec"},
							},
						},
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: operatorNs}}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}}}
				job.Status.Failed = 1
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, cv, job}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onDelete: func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*batchv1.Job); ok {
							return errors.New("failed to delete job")
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_failed_retain_resources_no_cleanup",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName:          "default",
						RetainResourcesOnCompletion: ToPtr(true),
					},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"}}
				job.Status.Failed = 1
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, cv, job, sa}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				if !ptr.Deref(out.Status.Completed, false) || ptr.Deref(out.Status.Status, "") != "Failed" || ptr.Deref(out.Status.Reason, "") != "MustGather Job pods failed" {
					t.Fatalf("unexpected status after failed without cleanup: %+v", out.Status)
				}
			},
		},
		{
			name: "reconcile_job_succeeded_status_update_fails",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: operatorNs}}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs}}
				job.Status.Succeeded = 1
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, cv, job}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					status: &failingStatusWriter{},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_failed_status_update_fails",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sec", Namespace: operatorNs}}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs}}
				job.Status.Failed = 1
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, cv, job}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					status: &failingStatusWriter{},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_deletion_finalizer_removal_update_fails",
			setupObjects: func() []client.Object {
				operatorNs := "must-gather-operator"
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: operatorNs}}
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{
						Name: "must-gather", Namespace: operatorNs,
						Finalizers:        []string{mustGatherFinalizer},
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
							},
						},
					},
				}
				return []client.Object{mg, secret}
			},
			interceptors: func() interceptClient {
				updateCount := 0
				return interceptClient{
					onUpdate: func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
						if mgObj, ok := obj.(*mustgatherv1.MustGather); ok {
							updateCount++
							// Fail the update when removing finalizer (after cleanup is done)
							if updateCount > 0 && !slices.Contains(mgObj.GetFinalizers(), mustGatherFinalizer) {
								return errors.New("failed to remove finalizer")
							}
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_add_finalizer_fails",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default", // Pre-initialized to skip IsInitialized update
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, sa}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onUpdate: func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
						if mgObj, ok := obj.(*mustgatherv1.MustGather); ok {
							// Fail when trying to add the finalizer (when finalizer is present in the object)
							if slices.Contains(mgObj.GetFinalizers(), mustGatherFinalizer) {
								return errors.New("failed to add finalizer")
							}
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_not_found_create_job_fails",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								Host:                           ptr.To("sftp.example.com"),
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
							},
						},
					},
				}
				userSecret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: operatorNs},
					Data: map[string][]byte{
						"username": []byte("testuser"),
						"password": []byte("testpass"),
						"host_key": []byte("sftp.example.com ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABgQC..."),
					},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, cv}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onCreate: func(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
						// Fail job creation
						if _, ok := obj.(*batchv1.Job); ok {
							return errors.New("failed to create job")
						}
						return nil
					},
				}
			},
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_lookup_error_non_notfound",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
							},
						},
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, userSecret, cv, sa}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						// Fail the initial job lookup with a non-NotFound error
						if _, ok := obj.(*batchv1.Job); ok && key.Name == "example-mustgather" && key.Namespace == "ns" {
							return errors.New("API server error - unable to look up job")
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_not_found_get_secret_returns_non_not_found_error",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
							},
						},
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				return []client.Object{mg, userSecret, cv, sa}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						// Return non-NotFound error when getting secret
						if _, ok := obj.(*corev1.Secret); ok && key.Namespace == "ns" && key.Name == "secret" {
							return errors.New("API server unavailable - failed to get operator secret")
						}
						return nil
					},
				}
			},
			expectError:    true,
			expectResult:   reconcile.Result{Requeue: true},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_image_validation_error_sets_imagestream_failure_status",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ImageStreamRef: &mustgatherv1.ImageStreamTagRef{Name: "nonexistent-is", Tag: "latest"},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status:     configv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}}},
				}
				return []client.Object{mg, sa, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				if ptr.Deref(out.Status.Status, "") != "Failed" {
					t.Fatalf("expected status Failed, got %s", ptr.Deref(out.Status.Status, ""))
				}
				if !ptr.Deref(out.Status.Completed, false) {
					t.Fatalf("expected Completed to be true")
				}
				var foundCondition bool
				for _, cond := range out.Status.Conditions {
					if cond.Type == "ReconcileError" {
						foundCondition = true
						if cond.Reason != "PreflightValidationFailed" {
							t.Fatalf("expected condition reason PreflightValidationFailed, got %s", cond.Reason)
						}
						break
					}
				}
				if !foundCondition {
					t.Fatalf("expected ReconcileError condition to be set")
				}
			},
		},
		{
			name: "reconcile_job_created_with_FILENAME_PREFIX_env_var",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1.UploadTargetSpec{
							Type: mustgatherv1.UploadTypeSFTP,
							SFTP: &mustgatherv1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "case-management-creds"},
							},
						},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "case-management-creds", Namespace: "ns"},
					Data: map[string][]byte{
						"username": []byte("testuser"),
						"password": []byte("testpass"),
					},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Spec:       configv1.ClusterVersionSpec{ClusterID: configv1.ClusterID("01234567-89ab-cdef-0123-456789abcdef")},
					Status:     configv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}}},
				}
				return []client.Object{mg, sa, secret, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "example-mustgather"}, job); err != nil {
					t.Fatalf("expected job to be created, got error: %v", err)
				}
				var uploadContainer *corev1.Container
				for i := range job.Spec.Template.Spec.Containers {
					if job.Spec.Template.Spec.Containers[i].Name == "upload" {
						uploadContainer = &job.Spec.Template.Spec.Containers[i]
						break
					}
				}
				if uploadContainer == nil {
					t.Fatal("upload container not found in job")
				}
				var filenamePrefixValue string
				var found bool
				for _, env := range uploadContainer.Env {
					if env.Name == "FILENAME_PREFIX" {
						filenamePrefixValue = env.Value
						found = true
						break
					}
				}
				if !found {
					t.Fatal("FILENAME_PREFIX env var not found in upload container")
				}
				if !strings.HasPrefix(filenamePrefixValue, "must-gather.local.") {
					t.Fatalf("expected FILENAME_PREFIX to start with 'must-gather.local.', got %q", filenamePrefixValue)
				}
				if !strings.Contains(filenamePrefixValue, "456789abcdef") {
					t.Fatalf("expected FILENAME_PREFIX to contain cluster ID suffix '456789abcdef', got %q", filenamePrefixValue)
				}
			},
		},
		{
			name: "reconcile_existing_job_does_not_regenerate_directory_name",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				existingJob := &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"},
					Spec: batchv1.JobSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "gather", Image: "img"},
								},
								RestartPolicy: corev1.RestartPolicyNever,
							},
						},
					},
					Status: batchv1.JobStatus{Active: 1},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status:     configv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}}},
				}
				return []client.Object{mg, sa, existingJob, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "example-mustgather"}, job); err != nil {
					t.Fatalf("expected job to still exist, got error: %v", err)
				}
				// The existing job should not have been recreated — upload container should have no FILENAME_PREFIX
				for _, c := range job.Spec.Template.Spec.Containers {
					if c.Name == "upload" {
						for _, env := range c.Env {
							if env.Name == "FILENAME_PREFIX" {
								t.Fatal("existing job should not have FILENAME_PREFIX injected on re-reconcile")
							}
						}
					}
				}
			},
		},
		{
			name: "reconcile_job_created_with_PVC_uses_generated_subpath",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						Storage: &mustgatherv1.Storage{
							Type: mustgatherv1.StorageTypePersistentVolume,
							PersistentVolume: mustgatherv1.PersistentVolumeConfig{
								Claim:   mustgatherv1.PersistentVolumeClaimReference{Name: "test-pvc"},
								SubPath: ptr.To("my-data"),
							},
						},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Spec:       configv1.ClusterVersionSpec{ClusterID: configv1.ClusterID("01234567-89ab-cdef-0123-456789abcdef")},
					Status:     configv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}}},
				}
				return []client.Object{mg, sa, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				job := &batchv1.Job{}
				if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: "ns", Name: "example-mustgather"}, job); err != nil {
					t.Fatalf("expected job to be created, got error: %v", err)
				}
				var gatherContainer *corev1.Container
				for i := range job.Spec.Template.Spec.Containers {
					if job.Spec.Template.Spec.Containers[i].Name == "gather" {
						gatherContainer = &job.Spec.Template.Spec.Containers[i]
						break
					}
				}
				if gatherContainer == nil {
					t.Fatal("gather container not found in job")
				}
				var outputMount *corev1.VolumeMount
				for i := range gatherContainer.VolumeMounts {
					if gatherContainer.VolumeMounts[i].Name == "must-gather-output" {
						outputMount = &gatherContainer.VolumeMounts[i]
						break
					}
				}
				if outputMount == nil {
					t.Fatal("output volume mount not found in gather container")
				}
				if !strings.HasPrefix(outputMount.SubPath, "my-data/must-gather.local.") {
					t.Fatalf("expected SubPath to start with 'my-data/must-gather.local.', got %q", outputMount.SubPath)
				}
			},
		},
		{
			name: "reconcile_imagestream_tag_not_found_sets_validation_failure",
			setupObjects: func() []client.Object {
				mg := &mustgatherv1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1.MustGatherSpec{
						ServiceAccountName: "default",
						ImageStreamRef:     &mustgatherv1.ImageStreamTagRef{Name: "my-is", Tag: "v2"},
					},
				}
				sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "ns"}}
				is := &imagev1.ImageStream{
					ObjectMeta: metav1.ObjectMeta{Name: "my-is", Namespace: operatorNs},
					Status: imagev1.ImageStreamStatus{
						Tags: []imagev1.NamedTagEventList{
							{Tag: "v1", Items: []imagev1.TagEvent{{DockerImageReference: "quay.io/image:v1"}}},
						},
					},
				}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status:     configv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}}},
				}
				return []client.Object{mg, sa, is, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				if ptr.Deref(out.Status.Status, "") != "Failed" {
					t.Fatalf("expected status Failed, got %s", ptr.Deref(out.Status.Status, ""))
				}
				if !ptr.Deref(out.Status.Completed, false) {
					t.Fatalf("expected Completed to be true")
				}
				if !strings.Contains(ptr.Deref(out.Status.Reason, ""), "tag v2 not found") {
					t.Fatalf("expected reason to mention tag not found, got %q", ptr.Deref(out.Status.Reason, ""))
				}
			},
		},
		{
			name: "reconcile_sftp_host_rejected_by_mustgatherpolicy_allowlist",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				return sftpAllowlistObjects("ns", ptr.To("disallowed.sftp.example.com"), allowSFTPHosts(defaultSFTPHost))
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				assertAllowlistRejected(t, cl, "ns")
				assertInheritedPolicy(t, cl, "ns", true)
			},
		},
		{
			name: "reconcile_sftp_host_allowed_by_mustgatherpolicy_creates_job",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				return sftpAllowlistObjects("ns", ptr.To("sftp.example.com"), allowSFTPHosts(defaultSFTPHost, "sftp.example.com"))
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				assertUploadHost(t, cl, "ns", "sftp.example.com")
				assertInheritedPolicy(t, cl, "ns", true)
			},
		},
		{
			name: "reconcile_omitted_sftp_host_uses_default_when_allowlisted",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				return sftpAllowlistObjects("ns", nil, allowSFTPHosts(defaultSFTPHost))
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				assertUploadHost(t, cl, "ns", defaultSFTPHost)
				assertInheritedPolicy(t, cl, "ns", true)
			},
		},
		{
			name: "reconcile_no_mustgatherpolicy_creates_job",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				return sftpAllowlistObjects("ns", ptr.To("sftp.example.com"), nil)
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				assertUploadHost(t, cl, "ns", "sftp.example.com")
				assertInheritedPolicy(t, cl, "ns", false)
			},
		},
		{
			name: "reconcile_mustgatherpolicy_without_upload_targets_rejects",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				policy := &mustgatherv1alpha1.MustGatherPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: mustGatherPolicyName},
					Spec:       &mustgatherv1alpha1.MustGatherPolicySpec{},
				}
				return sftpAllowlistObjects("ns", ptr.To("sftp.example.com"), policy)
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				assertAllowlistRejected(t, cl, "ns")
				assertInheritedPolicy(t, cl, "ns", true)
			},
		},
		{
			name: "reconcile_mustgatherpolicy_crd_not_served_creates_job",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				return sftpAllowlistObjects("ns", ptr.To("sftp.example.com"), nil)
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						if _, ok := obj.(*mustgatherv1alpha1.MustGatherPolicy); ok {
							return &apimeta.NoKindMatchError{
								GroupKind: schema.GroupKind{Group: "operator.openshift.io", Kind: "MustGatherPolicy"},
							}
						}
						return nil
					},
				}
			},
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				assertUploadHost(t, cl, "ns", "sftp.example.com")
				assertInheritedPolicy(t, cl, "ns", false)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			// Setup scheme
			s := runtime.NewScheme()
			_ = corev1.AddToScheme(s)
			if err := networkingv1.AddToScheme(s); err != nil {
				t.Fatal(err)
			}
			_ = batchv1.AddToScheme(s)
			_ = mustgatherv1.AddToScheme(s)
			_ = addMustGatherPolicyToScheme(s)
			_ = configv1.AddToScheme(s)
			_ = imagev1.Install(s)

			// Setup objects and client
			objects := tt.setupObjects()
			base := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()

			// Setup interceptor if needed
			interceptor := tt.interceptors()
			var cl client.Client = base
			if interceptor.onGet != nil || interceptor.onList != nil || interceptor.onDelete != nil || interceptor.onUpdate != nil || interceptor.onCreate != nil || interceptor.status != nil {
				interceptor.Client = base
				cl = interceptor
			}

			// Mock sftpDialFunc to avoid real network calls in tests
			// Save original and restore after test
			originalSftpDialFunc := sftpDialFunc
			defer func() { sftpDialFunc = originalSftpDialFunc }()

			// Mock SFTP dial function to always succeed
			sftpDialFunc = func(context.Context, sftptransport.Config) error {
				return nil // Mock success - allows validation to pass and test job creation logic
			}

			// Create reconciler
			r := &MustGatherReconciler{
				ReconcilerBase:             util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
				DefaultMustGatherImage:     "test-must-gather-image",
				OperatorNamespace:          operatorNs,
				OperatorServiceAccountName: mgconfig.OperatorName,
			}

			// Determine request based on test objects
			var req reconcile.Request
			for _, obj := range objects {
				if mgObj, ok := obj.(*mustgatherv1.MustGather); ok {
					req = reconcile.Request{NamespacedName: types.NamespacedName{Name: mgObj.Name, Namespace: mgObj.Namespace}}
					break
				}
			}
			// Default request if no MustGather object found
			if req.Name == "" {
				req = reconcile.Request{NamespacedName: types.NamespacedName{Name: "x", Namespace: "y"}}
			}

			if tt.setupEnv != nil {
				tt.setupEnv(t)
			}

			// Execute
			if tt.name != "reconcile_job_template_env_missing_returns_error" {
				t.Setenv("OPERATOR_IMAGE", "img")
			}
			t.Setenv("DEFAULT_MUST_GATHER_IMAGE", "test-must-gather-image")
			t.Setenv("OPERATOR_NAMESPACE", operatorNs)
			res, err := r.Reconcile(context.TODO(), req)

			// Assert error expectation
			if tt.expectError && err == nil {
				t.Fatalf("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Assert result expectation
			if res != tt.expectResult {
				t.Fatalf("expected result %+v, got %+v", tt.expectResult, res)
			}

			// Run post-test checks
			tt.postTestChecks(t, cl)
		})
	}
}

// Helper functions for tests from HEAD branch
func TestMustGatherController(t *testing.T) {
	mgObj := createMustGatherObject()
	secObj := createMustGatherSecretObject()
	saObj := createServiceAccountObject()
	t.Setenv("OPERATOR_IMAGE", "test-image")
	t.Setenv("DEFAULT_MUST_GATHER_IMAGE", "test-must-gather-image")
	t.Setenv("OPERATOR_NAMESPACE", "openshift-must-gather-operator")

	objs := []runtime.Object{
		mgObj,
		secObj,
		saObj,
	}
	cl, s := generateFakeClient(objs...)
	eventRec := &record.FakeRecorder{}
	var cfg *rest.Config

	r := MustGatherReconciler{
		ReconcilerBase:             util.NewReconcilerBase(cl, s, cfg, eventRec, nil),
		DefaultMustGatherImage:     "test-must-gather-image",
		OperatorNamespace:          "openshift-must-gather-operator",
		OperatorServiceAccountName: mgconfig.OperatorName,
	}

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Name:      mgObj.Name,
			Namespace: mgObj.Namespace,
		},
	}

	_, err := r.Reconcile(context.TODO(), req)
	if err != nil {
		t.Fatalf("reconcile: (%v)", err)
	}
}

func TestMustGatherControllerWithUploadTarget(t *testing.T) {
	tests := []struct {
		name                  string
		mustGather            *mustgatherv1.MustGather
		expectedContainers    int
		expectUploadContainer bool
	}{
		{
			name:                  "With UploadTarget",
			mustGather:            createMustGatherObjectWithUploadTarget(),
			expectedContainers:    2,
			expectUploadContainer: true,
		},
		{
			name:                  "Without UploadTarget",
			mustGather:            createMustGatherObjectWithoutUploadTarget(),
			expectedContainers:    1,
			expectUploadContainer: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEFAULT_MUST_GATHER_IMAGE", "test-must-gather-image")
			t.Setenv("OPERATOR_NAMESPACE", tt.mustGather.Namespace)
			t.Setenv("OPERATOR_IMAGE", "test-image")
			secObj := createMustGatherSecretObject()
			saObj := createServiceAccountObject()
			objs := []runtime.Object{tt.mustGather, secObj, saObj}
			cl, s := generateFakeClient(objs...)
			eventRec := &record.FakeRecorder{}
			var cfg *rest.Config
			r := MustGatherReconciler{
				ReconcilerBase:             util.NewReconcilerBase(cl, s, cfg, eventRec, nil),
				DefaultMustGatherImage:     "test-must-gather-image",
				OperatorNamespace:          tt.mustGather.Namespace,
				OperatorServiceAccountName: mgconfig.OperatorName,
			}
			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      tt.mustGather.Name,
					Namespace: tt.mustGather.Namespace,
				},
			}
			_, err := r.Reconcile(context.TODO(), req)
			if err != nil {
				t.Fatalf("reconcile: (%v)", err)
			}
			job, err := r.getJobFromInstance(context.TODO(), logf.Log, tt.mustGather)
			if err != nil {
				t.Fatalf("getJobFromInstance : (%v)", err)
			}
			if len(job.Spec.Template.Spec.Containers) != tt.expectedContainers {
				t.Errorf("expected %d containers, got %d", tt.expectedContainers, len(job.Spec.Template.Spec.Containers))
			}
			hasUploadContainer := false
			for _, container := range job.Spec.Template.Spec.Containers {
				if container.Name == "upload" {
					hasUploadContainer = true
					break
				}
			}
			if hasUploadContainer != tt.expectUploadContainer {
				t.Errorf("expected upload container to be %v, but it was %v", tt.expectUploadContainer, hasUploadContainer)
			}
		})
	}
}

func createMustGatherObject() *mustgatherv1.MustGather {
	return &mustgatherv1.MustGather{
		TypeMeta: metav1.TypeMeta{
			Kind: "MustGather",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-mustgather",
			Namespace: "openshift-must-gather-operator",
		},
		Spec: mustgatherv1.MustGatherSpec{},
	}
}

func createMustGatherObjectWithUploadTarget() *mustgatherv1.MustGather {
	mg := createMustGatherObject()
	mg.Spec.UploadTarget = &mustgatherv1.UploadTargetSpec{
		Type: mustgatherv1.UploadTypeSFTP,
		SFTP: &mustgatherv1.SFTPSpec{
			CaseID: "01234567",
			CaseManagementAccountSecretRef: corev1.LocalObjectReference{
				Name: "case-management-creds",
			},
			InternalUser: ptr.To(true),
			Host:         ptr.To("sftp.example.com"),
		},
	}
	return mg
}

func createMustGatherObjectWithoutUploadTarget() *mustgatherv1.MustGather {
	mg := createMustGatherObject()
	mg.Spec.UploadTarget = nil
	return mg
}

func createMustGatherSecretObject() *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind: "Secret",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "case-management-creds",
			Namespace: "openshift-must-gather-operator",
		},
	}
}

// createServiceAccountObject creates a default ServiceAccount object for testing purposes.
// It returns a ServiceAccount named "default" in the openshift-must-gather-operator namespace.
func createServiceAccountObject() *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind: "ServiceAccount",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "openshift-must-gather-operator",
		},
	}
}

func allowSFTPHosts(hosts ...string) *mustgatherv1alpha1.MustGatherPolicy {
	return &mustgatherv1alpha1.MustGatherPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: mustGatherPolicyName},
		Spec: &mustgatherv1alpha1.MustGatherPolicySpec{
			UploadTargets: &mustgatherv1alpha1.UploadTargetPolicy{
				AllowedTypes: []mustgatherv1alpha1.UploadType{mustgatherv1alpha1.UploadTypeSFTP},
				SFTP:         &mustgatherv1alpha1.SFTPUploadTargetPolicy{AllowedHosts: hosts},
			},
		},
	}
}

func sftpAllowlistObjects(namespace string, host *string, policy *mustgatherv1alpha1.MustGatherPolicy) []client.Object {
	mg := &mustgatherv1.MustGather{
		ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: namespace, Finalizers: []string{mustGatherFinalizer}},
		Spec: mustgatherv1.MustGatherSpec{
			ServiceAccountName: "default",
			UploadTarget: &mustgatherv1.UploadTargetSpec{
				Type: mustgatherv1.UploadTypeSFTP,
				SFTP: &mustgatherv1.SFTPSpec{
					Host:                           host,
					CaseID:                         "12345678",
					CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
				},
			},
		},
	}
	userSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: namespace},
		Data: map[string][]byte{
			"username": []byte("testuser"),
			"password": []byte("testpass"),
		},
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: namespace}}
	cv := &configv1.ClusterVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "version"},
		Status:     configv1.ClusterVersionStatus{History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}}},
	}
	objects := []client.Object{mg, userSecret, sa, cv}
	if policy != nil {
		objects = append(objects, policy)
	}
	return objects
}

func assertAllowlistRejected(t *testing.T, cl client.Client, namespace string) {
	t.Helper()
	out := &mustgatherv1.MustGather{}
	if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: namespace}, out); getErr != nil {
		t.Fatalf("failed to get mustgather: %v", getErr)
	}
	if ptr.Deref(out.Status.Status, "") != "Failed" {
		t.Fatalf("expected status Failed, got %s", ptr.Deref(out.Status.Status, ""))
	}
	if !ptr.Deref(out.Status.Completed, false) {
		t.Fatalf("expected Completed to be true")
	}
	if !strings.Contains(ptr.Deref(out.Status.Reason, ""), ValidationSFTPHostAllowlist) {
		t.Fatalf("expected reason to mention allowlist validation, got %q", ptr.Deref(out.Status.Reason, ""))
	}
	job := &batchv1.Job{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: "example-mustgather"}, job); !apierrors.IsNotFound(err) {
		t.Fatalf("expected job not to be created, got err=%v job=%v", err, job)
	}
}

func TestRunningJobKeepsInheritedPolicySnapshot(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "img")
	t.Setenv("DEFAULT_MUST_GATHER_IMAGE", "test-must-gather-image")
	t.Setenv("OPERATOR_NAMESPACE", "must-gather-operator")

	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := batchv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := mustgatherv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := addMustGatherPolicyToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := imagev1.Install(s); err != nil {
		t.Fatal(err)
	}

	policy := allowSFTPHosts(defaultSFTPHost, "sftp.example.com")
	policy.Generation = 3
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(sftpAllowlistObjects("ns", ptr.To("sftp.example.com"), policy)...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()

	original := sftpDialFunc
	t.Cleanup(func() { sftpDialFunc = original })
	sftpDialFunc = func(context.Context, sftptransport.Config) error { return nil }

	r := &MustGatherReconciler{
		ReconcilerBase:             util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
		DefaultMustGatherImage:     "test-must-gather-image",
		OperatorNamespace:          "must-gather-operator",
		OperatorServiceAccountName: mgconfig.OperatorName,
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}}
	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	assertInheritedPolicy(t, cl, "ns", true)

	stored := &mustgatherv1.MustGather{}
	if err := cl.Get(context.TODO(), req.NamespacedName, stored); err != nil {
		t.Fatal(err)
	}
	wantRV := stored.Status.InheritsPolicy.ResourceVersion
	wantGen := *stored.Status.InheritsPolicy.ObservedGeneration

	live := &mustgatherv1alpha1.MustGatherPolicy{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: mustGatherPolicyName}, live); err != nil {
		t.Fatal(err)
	}
	live.Generation = 9
	live.Spec.UploadTargets.SFTP.AllowedHosts = []string{defaultSFTPHost}
	if err := cl.Update(context.TODO(), live); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: mustGatherPolicyName}, live); err != nil {
		t.Fatal(err)
	}
	if live.ResourceVersion == wantRV && live.Generation == wantGen {
		t.Fatal("policy update did not change the observed revision")
	}

	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	out := &mustgatherv1.MustGather{}
	if err := cl.Get(context.TODO(), req.NamespacedName, out); err != nil {
		t.Fatal(err)
	}
	got := out.Status.InheritsPolicy
	if got == nil || got.ResourceVersion != wantRV || got.ObservedGeneration == nil || *got.ObservedGeneration != wantGen {
		t.Fatalf("inheritsPolicy = %#v, want resourceVersion %s generation %d", got, wantRV, wantGen)
	}
}

func TestMustGatherPolicyReader(t *testing.T) {
	cached := fake.NewClientBuilder().Build()
	direct := fake.NewClientBuilder().Build()
	withReader := &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(cached, runtime.NewScheme(), &rest.Config{}, nil, direct),
	}
	if withReader.mustGatherPolicyReader() != direct {
		t.Fatal("expected the API reader")
	}
	withoutReader := &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(cached, runtime.NewScheme(), &rest.Config{}, nil, nil),
	}
	if withoutReader.mustGatherPolicyReader() != cached {
		t.Fatal("expected the cached client")
	}
}

func TestJobCreateRecordsPolicyReadForThatComputation(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "img")
	t.Setenv("DEFAULT_MUST_GATHER_IMAGE", "test-must-gather-image")
	t.Setenv("OPERATOR_NAMESPACE", "must-gather-operator")

	original := sftpDialFunc
	t.Cleanup(func() { sftpDialFunc = original })
	sftpDialFunc = func(context.Context, sftptransport.Config) error { return nil }

	newReconciler := func(t *testing.T, objects []client.Object) (client.Client, *MustGatherReconciler) {
		t.Helper()
		s := runtime.NewScheme()
		for _, add := range []func(*runtime.Scheme) error{
			corev1.AddToScheme,
			networkingv1.AddToScheme,
			batchv1.AddToScheme,
			mustgatherv1.AddToScheme,
			addMustGatherPolicyToScheme,
			configv1.AddToScheme,
			imagev1.Install,
		} {
			if err := add(s); err != nil {
				t.Fatal(err)
			}
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()
		r := &MustGatherReconciler{
			ReconcilerBase:             util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
			DefaultMustGatherImage:     "test-must-gather-image",
			OperatorNamespace:          "must-gather-operator",
			OperatorServiceAccountName: mgconfig.OperatorName,
		}
		return cl, r
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}}

	t.Run("deleted policy is cleared when the job is computed", func(t *testing.T) {
		policy := allowSFTPHosts(defaultSFTPHost)
		policy.Generation = 3
		objects := sftpAllowlistObjects("ns", nil, policy)
		var initial []client.Object
		var secret *corev1.Secret
		for _, obj := range objects {
			if s, ok := obj.(*corev1.Secret); ok {
				secret = s
				continue
			}
			initial = append(initial, obj)
		}
		cl, r := newReconciler(t, initial)

		if _, err := r.Reconcile(context.TODO(), req); err == nil {
			t.Fatal("expected secret-not-found error before the job exists")
		}
		job := &batchv1.Job{}
		if err := cl.Get(context.TODO(), req.NamespacedName, job); !apierrors.IsNotFound(err) {
			t.Fatalf("expected no job before the secret exists, err=%v", err)
		}
		assertInheritedPolicy(t, cl, "ns", true)

		if err := cl.Delete(context.TODO(), policy); err != nil {
			t.Fatal(err)
		}
		if err := cl.Create(context.TODO(), secret); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(context.TODO(), req); err != nil {
			t.Fatalf("job create reconcile: %v", err)
		}
		assertInheritedPolicy(t, cl, "ns", false)
		assertUploadHost(t, cl, "ns", defaultSFTPHost)
	})

	t.Run("job create records the generation read for that computation", func(t *testing.T) {
		policy := allowSFTPHosts(defaultSFTPHost)
		policy.Generation = 3
		objects := sftpAllowlistObjects("ns", nil, policy)
		var initial []client.Object
		var secret *corev1.Secret
		for _, obj := range objects {
			if s, ok := obj.(*corev1.Secret); ok {
				secret = s
				continue
			}
			initial = append(initial, obj)
		}
		cl, r := newReconciler(t, initial)

		if _, err := r.Reconcile(context.TODO(), req); err == nil {
			t.Fatal("expected secret-not-found error before the job exists")
		}

		live := &mustgatherv1alpha1.MustGatherPolicy{}
		if err := cl.Get(context.TODO(), types.NamespacedName{Name: mustGatherPolicyName}, live); err != nil {
			t.Fatal(err)
		}
		live.Generation = 9
		if err := cl.Update(context.TODO(), live); err != nil {
			t.Fatal(err)
		}
		if err := cl.Create(context.TODO(), secret); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(context.TODO(), req); err != nil {
			t.Fatalf("job create reconcile: %v", err)
		}
		assertInheritedPolicy(t, cl, "ns", true)
		assertUploadHost(t, cl, "ns", defaultSFTPHost)
	})
}

func assertInheritedPolicy(t *testing.T, cl client.Client, namespace string, wantPolicy bool) {
	t.Helper()
	out := &mustgatherv1.MustGather{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: namespace}, out); err != nil {
		t.Fatalf("failed to get mustgather: %v", err)
	}
	var got *mustgatherv1.InheritedPolicy
	if out.Status != nil {
		got = out.Status.InheritsPolicy
	}
	if !wantPolicy {
		if got != nil {
			t.Fatalf("expected inheritsPolicy to be unset, got %#v", got)
		}
		return
	}
	policy := &mustgatherv1alpha1.MustGatherPolicy{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: mustGatherPolicyName}, policy); err != nil {
		t.Fatalf("failed to get MustGatherPolicy: %v", err)
	}
	if got == nil {
		t.Fatal("expected inheritsPolicy to be set")
	}
	if got.APIVersion != mustgatherv1alpha1.GroupVersion.String() || got.Kind != mustGatherPolicyKind ||
		got.Name != policy.Name || got.UID != policy.UID || got.ResourceVersion != policy.ResourceVersion ||
		got.Namespace != "" || got.FieldPath != "" ||
		got.ObservedGeneration == nil || *got.ObservedGeneration != policy.Generation {
		t.Fatalf("inheritsPolicy = %#v, policy uid=%s rv=%s generation=%d", got, policy.UID, policy.ResourceVersion, policy.Generation)
	}
}

func assertUploadHost(t *testing.T, cl client.Client, namespace, wantHost string) {
	t.Helper()
	job := &batchv1.Job{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: "example-mustgather"}, job); err != nil {
		t.Fatalf("expected job to be created, got error: %v", err)
	}
	for _, container := range job.Spec.Template.Spec.Containers {
		if container.Name != "upload" {
			continue
		}
		for _, env := range container.Env {
			if env.Name == uploadEnvHost && env.Value == wantHost {
				return
			}
		}
	}
	t.Fatalf("expected upload container host %q", wantHost)
}

func generateFakeClient(objs ...runtime.Object) (client.Client, *runtime.Scheme) {
	s := scheme.Scheme
	s.AddKnownTypes(mustgatherv1.GroupVersion, &mustgatherv1.MustGather{})
	_ = addMustGatherPolicyToScheme(s)
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(objs...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()
	return cl, s
}

func TestReconcileJobCreateFailureKeepsProxyCredentialsPrivate(t *testing.T) {
	proxyPassword := rand.Text()
	proxyURL := "http://fixture-user:" + proxyPassword + "@proxy.example.test:3128"
	t.Setenv("OPERATOR_IMAGE", "test-operator-image")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", proxyURL)
	originalDial := sftpDialFunc
	t.Cleanup(func() { sftpDialFunc = originalDial })
	sftpDialFunc = func(context.Context, sftptransport.Config) error { return nil }

	instance := createMustGatherObjectWithUploadTarget()
	instance.UID = "fixture-mustgather"
	instance.Finalizers = []string{mustGatherFinalizer}
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: instance.Spec.ServiceAccountName, Namespace: instance.Namespace},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: instance.Spec.UploadTarget.SFTP.CaseManagementAccountSecretRef.Name, Namespace: instance.Namespace},
		Data:       map[string][]byte{"username": []byte("fixture"), "password": []byte("fixture-sftp-password")},
	}
	cl, s := generateFakeClient(instance, sa, secret)
	var logs strings.Builder
	logger := funcr.New(func(_, line string) { logs.WriteString(line + "\n") }, funcr.Options{})
	originalLogger := log
	t.Cleanup(func() { log = originalLogger })
	log = logger
	recorder := record.NewFakeRecorder(4)
	rejected := false
	r := &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(interceptClient{Client: cl, onCreate: func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
			job, ok := obj.(*batchv1.Job)
			if !ok {
				return nil
			}
			rejected = true
			if !metav1.IsControlledBy(job, instance) || job.Namespace != instance.Namespace {
				t.Fatalf("Job lost its owner or namespace")
			}
			upload := findUploadContainerInJob(t, job)
			want := corev1.EnvVar{Name: "https_proxy", Value: proxyURL}
			if !slices.ContainsFunc(upload.Env, func(env corev1.EnvVar) bool { return env.Name == want.Name && env.Value == want.Value }) {
				t.Fatal("expected authenticated proxy in the upload Job")
			}
			return apierrors.NewBadRequest("admission rejected an environment value: " + proxyURL)
		}}, s, &rest.Config{}, recorder, nil),
		DefaultMustGatherImage: "test-must-gather-image",
	}
	ctx := logf.IntoContext(t.Context(), logger)
	key := client.ObjectKeyFromObject(instance)
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	if !rejected || err == nil || err.Error() != "unable to create must-gather Job" {
		t.Fatal("Reconcile did not report a sanitized Job creation failure")
	}
	event := ""
	select {
	case event = <-recorder.Events:
	default:
		t.Fatal("expected a Job creation error event")
	}
	if !strings.Contains(logs.String(), "Job creation failed") || !strings.Contains(event, "unable to create must-gather Job") {
		t.Fatal("missing Job creation diagnostic")
	}
	if strings.Contains(logs.String(), proxyPassword) || strings.Contains(event, proxyPassword) {
		t.Fatal("a Job diagnostic disclosed proxy credentials")
	}
}

// TestSFTPCredentialValidation tests the credential validation logic added in the controller
func TestSFTPCredentialValidation(t *testing.T) {
	// Setup scheme
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = mustgatherv1.AddToScheme(s)
	_ = addMustGatherPolicyToScheme(s)
	_ = batchv1.AddToScheme(s)
	if err := networkingv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name                      string
		secret                    *corev1.Secret
		mustgather                *mustgatherv1.MustGather
		mockSFTPDialFunc          func(context.Context, sftptransport.Config) error
		expectError               bool
		expectedStatus            string
		expectedCompleted         bool
		expectedReasonContains    string
		forbiddenReasonSubstrings []string
		checkLastUpdate           bool
		checkCondition            bool
		expectedConditionReason   string
		expectedConditionMessage  string
	}{
		{
			name: "missing username field in secret",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"password": []byte("password123"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc:         nil, // Won't be called
			expectError:              false,
			expectedStatus:           "Failed",
			expectedCompleted:        true,
			expectedReasonContains:   "missing required field 'username'",
			checkLastUpdate:          true,
			checkCondition:           true,
			expectedConditionReason:  "PreflightValidationFailed",
			expectedConditionMessage: "missing required field 'username'",
		},
		{
			name: "empty username in secret",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte(""),
					"password": []byte("password123"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc:         nil,
			expectError:              false,
			expectedStatus:           "Failed",
			expectedCompleted:        true,
			expectedReasonContains:   "missing required field 'username'",
			checkLastUpdate:          true,
			checkCondition:           true,
			expectedConditionReason:  "PreflightValidationFailed",
			expectedConditionMessage: "missing required field 'username'",
		},
		{
			name: "missing password field in secret",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte("testuser"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc:         nil,
			expectError:              false,
			expectedStatus:           "Failed",
			expectedCompleted:        true,
			expectedReasonContains:   "missing required field 'password'",
			checkLastUpdate:          true,
			checkCondition:           true,
			expectedConditionReason:  "PreflightValidationFailed",
			expectedConditionMessage: "missing required field 'password'",
		},
		{
			name: "empty password in secret",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte("testuser"),
					"password": []byte(""),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc:         nil,
			expectError:              false,
			expectedStatus:           "Failed",
			expectedCompleted:        true,
			expectedReasonContains:   "missing required field 'password'",
			checkLastUpdate:          true,
			checkCondition:           true,
			expectedConditionReason:  "PreflightValidationFailed",
			expectedConditionMessage: "missing required field 'password'",
		},
		{
			name: "SFTP connection validation fails",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte("testuser"),
					"password": []byte("password123"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc: func(context.Context, sftptransport.Config) error {
				return errors.New("SFTP connection failed: authentication failed")
			},
			expectError:               false,
			expectedStatus:            "Failed",
			expectedCompleted:         true,
			expectedReasonContains:    "SFTP validation failed: " + sftpValidationFailedUserMessage,
			forbiddenReasonSubstrings: []string{"authentication failed", "SFTP connection failed"},
			checkLastUpdate:           true,
			checkCondition:            true,
			expectedConditionReason:   "PreflightValidationFailed",
			expectedConditionMessage:  "SFTP validation failed: " + sftpValidationFailedUserMessage,
		},
		{
			name: "SFTP connection refused does not leak host reachability in status",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte("testuser"),
					"password": []byte("password123"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc: func(context.Context, sftptransport.Config) error {
				return errors.New("Connection refused: SFTP server is not running or port is blocked: dial tcp 10.0.0.1:22: connect: connection refused")
			},
			expectError:               false,
			expectedStatus:            "Failed",
			expectedCompleted:         true,
			expectedReasonContains:    "SFTP validation failed: " + sftpValidationFailedUserMessage,
			forbiddenReasonSubstrings: []string{"connection refused", "10.0.0.1", "SFTP server is not running", "port is blocked"},
			checkLastUpdate:           true,
			checkCondition:            true,
			expectedConditionReason:   "PreflightValidationFailed",
			expectedConditionMessage:  "SFTP validation failed: " + sftpValidationFailedUserMessage,
		},
		{
			name: "SFTP validation transient error exhausts retries",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte("testuser"),
					"password": []byte("password123"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc: func(context.Context, sftptransport.Config) error {
				// Use context.DeadlineExceeded to simulate a transient error
				// Local retry will exhaust all attempts and then fail
				return context.DeadlineExceeded
			},
			expectError:               false,
			expectedStatus:            "Failed",
			expectedCompleted:         true,
			expectedReasonContains:    "SFTP validation failed: " + sftpValidationFailedUserMessage,
			forbiddenReasonSubstrings: []string{"timed out", "DeadlineExceeded", "deadline exceeded"},
			checkLastUpdate:           true,
			checkCondition:            true,
			expectedConditionReason:   "PreflightValidationFailed",
			expectedConditionMessage:  "SFTP validation failed: " + sftpValidationFailedUserMessage,
		},
		{
			name: "valid credentials and successful SFTP validation",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test-ns",
				},
				Data: map[string][]byte{
					"username": []byte("testuser"),
					"password": []byte("password123"),
				},
			},
			mustgather: &mustgatherv1.MustGather{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-mg",
					Namespace:  "test-ns",
					Finalizers: []string{mustGatherFinalizer},
				},
				Spec: mustgatherv1.MustGatherSpec{
					ServiceAccountName: "default",
					UploadTarget: &mustgatherv1.UploadTargetSpec{
						Type: mustgatherv1.UploadTypeSFTP,
						SFTP: &mustgatherv1.SFTPSpec{
							CaseID:                         "12345678",
							CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "test-secret"},
							Host:                           ptr.To("sftp.example.com"),
						},
					},
				},
			},
			mockSFTPDialFunc: func(context.Context, sftptransport.Config) error {
				return nil // Success
			},
			expectError: false,
			// When validation succeeds, job creation is attempted (not tested here)
			checkLastUpdate: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup environment
			t.Setenv("OPERATOR_IMAGE", "test-image")

			// Create fake client with test objects
			// Include a "default" ServiceAccount matching the spec; the controller validates it exists before SFTP validation
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: tt.mustgather.Namespace}}
			objects := []client.Object{tt.mustgather, tt.secret, sa}
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()

			// Create reconciler
			r := &MustGatherReconciler{
				ReconcilerBase:             util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
				DefaultMustGatherImage:     "test-must-gather-image",
				OperatorNamespace:          "must-gather-operator",
				OperatorServiceAccountName: mgconfig.OperatorName,
			}

			// Mock the SFTP dial function if provided
			originalDialFunc := sftpDialFunc
			defer func() { sftpDialFunc = originalDialFunc }()
			if tt.mockSFTPDialFunc != nil {
				sftpDialFunc = tt.mockSFTPDialFunc
			} else {
				// Safety: fail if the dial is called unexpectedly
				sftpDialFunc = func(context.Context, sftptransport.Config) error {
					t.Fatal("sftpDialFunc called unexpectedly")
					return nil
				}
			}

			// Execute reconcile
			// Result is ignored as we only care about error state for validation tests
			_, err := r.Reconcile(context.Background(), reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      tt.mustgather.Name,
					Namespace: tt.mustgather.Namespace,
				},
			})

			// Check error expectation
			if tt.expectError && err == nil {
				t.Errorf("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}

			// Get updated MustGather to check status
			updatedMG := &mustgatherv1.MustGather{}
			if getErr := cl.Get(context.Background(), types.NamespacedName{
				Name:      tt.mustgather.Name,
				Namespace: tt.mustgather.Namespace,
			}, updatedMG); getErr != nil {
				t.Fatalf("failed to get updated MustGather: %v", getErr)
			}

			// Check status fields if expected
			if updatedMG.Status == nil {
				updatedMG.Status = &mustgatherv1.MustGatherStatus{}
			}
			if tt.expectedStatus != "" {
				if ptr.Deref(updatedMG.Status.Status, "") != tt.expectedStatus {
					t.Errorf("expected status %q, got %q", tt.expectedStatus, ptr.Deref(updatedMG.Status.Status, ""))
				}
			}

			if ptr.Deref(updatedMG.Status.Completed, false) != tt.expectedCompleted {
				t.Errorf("expected completed %v, got %v", tt.expectedCompleted, ptr.Deref(updatedMG.Status.Completed, false))
			}

			if tt.expectedReasonContains != "" {
				if !strings.Contains(ptr.Deref(updatedMG.Status.Reason, ""), tt.expectedReasonContains) {
					t.Errorf("expected reason to contain %q, got %q", tt.expectedReasonContains, ptr.Deref(updatedMG.Status.Reason, ""))
				}
			}

			reason := ptr.Deref(updatedMG.Status.Reason, "")
			for _, forbidden := range tt.forbiddenReasonSubstrings {
				if strings.Contains(strings.ToLower(reason), strings.ToLower(forbidden)) {
					t.Errorf("status reason must not contain %q, got %q", forbidden, reason)
				}
			}

			// Check LastUpdate was set
			if tt.checkLastUpdate {
				if updatedMG.Status.LastUpdate == nil || updatedMG.Status.LastUpdate.IsZero() {
					t.Errorf("expected LastUpdate to be set, but it was zero")
				}
			}

			// Check condition was set correctly
			if tt.checkCondition {
				if len(updatedMG.Status.Conditions) == 0 {
					t.Errorf("expected conditions to be set, but none were found")
				} else {
					var foundCondition *metav1.Condition
					for i := range updatedMG.Status.Conditions {
						if updatedMG.Status.Conditions[i].Type == "ReconcileError" {
							foundCondition = &updatedMG.Status.Conditions[i]
							break
						}
					}
					if foundCondition == nil {
						t.Errorf("expected ReconcileError condition to be set")
					} else {
						if foundCondition.Status != metav1.ConditionTrue {
							t.Errorf("expected condition status to be True, got %v", foundCondition.Status)
						}
						if tt.expectedConditionReason != "" && foundCondition.Reason != tt.expectedConditionReason {
							t.Errorf("expected condition reason %q, got %q", tt.expectedConditionReason, foundCondition.Reason)
						}
						if tt.expectedConditionMessage != "" && !strings.Contains(foundCondition.Message, tt.expectedConditionMessage) {
							t.Errorf("expected condition message to contain %q, got %q", tt.expectedConditionMessage, foundCondition.Message)
						}
						for _, forbidden := range tt.forbiddenReasonSubstrings {
							if strings.Contains(strings.ToLower(foundCondition.Message), strings.ToLower(forbidden)) {
								t.Errorf("condition message must not contain %q, got %q", forbidden, foundCondition.Message)
							}
						}
					}
				}
			}
		})
	}
}

func TestReconcileSharedSFTPPreflight(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "test-operator-image")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://unused.invalid:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "http://lowercase.invalid:1")

	tlsFixture := httptest.NewTLSServer(http.NotFoundHandler())
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsFixture.Certificate().Raw}))
	tlsFixture.Close()
	transientRead := errors.New("fixture API read interrupted")
	const caFailure = "trusted CA validation failed: configured CA bundle is empty or unusable"
	const sftpFailure = "SFTP validation failed: " + sftpValidationFailedUserMessage
	for _, tc := range []struct {
		name        string
		mode        string
		configured  bool
		caMissing   bool
		managed     bool
		bundle      string
		binary      bool
		readError   error
		dialError   error
		proxyURL    string
		cancel      bool
		wantCalls   int
		wantRetry   bool
		wantFailure string
		wantJob     bool
	}{
		{name: "unconfigured system roots and default host", wantCalls: 1, wantJob: true},
		{name: "configured managed bundle ready", configured: true, managed: true, bundle: ca, wantCalls: 1, wantJob: true},
		{name: "configured binary bundle ready", configured: true, binary: true, bundle: ca, wantCalls: 1, wantJob: true},
		{name: "CA ConfigMap missing", configured: true, caMissing: true, wantRetry: true},
		{name: "managed CA bundle unavailable", configured: true, managed: true, wantRetry: true},
		{name: "CA readiness precedes proxy policy validation", configured: true, managed: true, proxyURL: "http://proxy.test:bad", wantRetry: true},
		{name: "CA ConfigMap read interrupted", configured: true, bundle: ca, readError: transientRead},
		{name: "static CA bundle missing", configured: true, wantFailure: caFailure},
		{name: "configured CA bundle malformed", configured: true, managed: true, bundle: "invalid PEM", wantFailure: caFailure},
		{name: "gather-only waits for a managed bundle", mode: "gather", configured: true, managed: true, wantRetry: true},
		{name: "gather-only rejects invalid static trust", mode: "gather", configured: true, bundle: "invalid PEM", wantFailure: caFailure},
		{name: "obfuscation-only waits for a ConfigMap", mode: "obfuscate", configured: true, caMissing: true, wantRetry: true},
		{name: "obfuscation-only accepts ready trust", mode: "obfuscate", configured: true, managed: true, bundle: ca, wantJob: true},
		{name: "invalid proxy URL", proxyURL: "socks5://fixture-user:private@proxy.test", wantCalls: 1, wantFailure: "proxy settings validation failed: invalid proxy URL"},
		{name: "dial timeout exhausted", dialError: context.DeadlineExceeded, wantCalls: 3, wantFailure: sftpFailure},
		{name: "reconcile canceled during dial", cancel: true, dialError: context.Canceled, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := createMustGatherObjectWithUploadTarget()
			mg.Finalizers = []string{mustGatherFinalizer}
			mg.Spec.ServiceAccountName = "default"
			mg.Spec.UploadTarget.SFTP.Host = nil
			if tc.mode != "" {
				mg.Spec.UploadTarget = nil
			}
			if tc.mode == "obfuscate" {
				mg.Spec.Obfuscate = &mustgatherv1.ObfuscateConfig{Enabled: ptr.To(true)}
			}
			secret := createMustGatherSecretObject()
			secret.Data = map[string][]byte{"username": []byte("fixture"), "password": []byte("fixture-password")}
			objects := []runtime.Object{mg, createServiceAccountObject(), secret}
			var cmName string
			if tc.configured {
				cmName = "test-ca"
			}
			if tc.configured && !tc.caMissing {
				cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: mg.Namespace}}
				if tc.managed {
					cm.Labels = map[string]string{trustedCAInjectionLabel: "true"}
				}
				if tc.binary {
					cm.BinaryData = map[string][]byte{trustedCABundleKey: []byte(tc.bundle)}
				} else if tc.bundle != "" {
					cm.Data = map[string]string{trustedCABundleKey: tc.bundle}
				}
				objects = append(objects, cm)
			}

			cl, s := generateFakeClient(objects...)
			recorder := record.NewFakeRecorder(10)
			r := &MustGatherReconciler{
				ReconcilerBase: util.NewReconcilerBase(interceptClient{Client: cl, onGet: func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
					if _, ok := obj.(*corev1.ConfigMap); ok {
						return tc.readError
					}
					return nil
				}}, s, nil, recorder, nil),
				DefaultMustGatherImage: "test-gather-image",
				OperatorNamespace:      mg.Namespace,
				TrustedCAConfigMap:     cmName,
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			originalDial := sftpDialFunc
			t.Cleanup(func() { sftpDialFunc = originalDial })
			if tc.proxyURL != "" {
				t.Setenv("HTTPS_PROXY", tc.proxyURL)
			}
			var calls int
			sftpDialFunc = func(ctx context.Context, cfg sftptransport.Config) error {
				calls++
				if calls > tc.wantCalls {
					t.Fatal("unexpected SFTP preflight attempt")
				}
				if cfg.Target != sftptransport.DefaultHost || cfg.Username != "fixture" || cfg.Password != "fixture-password" {
					t.Fatal("unexpected SFTP preflight inputs")
				}
				if (cfg.ProxyCAPEM != nil) != tc.configured || string(cfg.ProxyCAPEM) != tc.bundle {
					t.Fatal("preflight did not use the effective configured CA")
				}
				if cfg.Proxy.HTTPS != os.Getenv("HTTPS_PROXY") || cfg.Proxy.HTTP != "http://lowercase.invalid:1" {
					t.Fatal("preflight did not resolve effective proxy values")
				}
				if tc.proxyURL != "" {
					return checkSFTPConnection(ctx, cfg)
				}
				if tc.cancel {
					cancel()
				}
				return tc.dialError
			}

			key := client.ObjectKeyFromObject(mg)
			request := reconcile.Request{NamespacedName: key}
			errorsBefore := metricValue(t, localmetrics.MetricMustGatherErrors)
			validationBefore := metricValue(t, localmetrics.MetricMustGatherValidationErrors)
			res, err := r.Reconcile(ctx, request)
			wantResult := reconcile.Result{}
			if tc.wantRetry {
				wantResult.RequeueAfter = trustedCARequeueDelay
			}
			if res != wantResult || !errors.Is(err, tc.readError) || calls != tc.wantCalls {
				t.Fatalf("reconcile result %+v, err %v, attempts %d", res, err, calls)
			}

			updated := &mustgatherv1.MustGather{}
			if err := cl.Get(t.Context(), key, updated); err != nil {
				t.Fatal(err)
			}
			wantFailures := float64(0)
			if tc.wantFailure != "" {
				wantFailures = 1
				if updated.Status == nil || !ptr.Deref(updated.Status.Completed, false) ||
					ptr.Deref(updated.Status.Status, "") != "Failed" || ptr.Deref(updated.Status.Reason, "") != tc.wantFailure {
					t.Fatalf("expected sanitized terminal status, got %+v", updated.Status)
				}
				condition := apimeta.FindStatusCondition(updated.Status.Conditions, "ReconcileError")
				if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "PreflightValidationFailed" || condition.Message != tc.wantFailure {
					t.Fatalf("expected sanitized validation condition, got %+v", condition)
				}
				select {
				case event := <-recorder.Events:
					if event != "Warning ProcessingError "+tc.wantFailure {
						t.Fatalf("unexpected event %q", event)
					}
				default:
					t.Fatal("missing terminal validation event")
				}
				if _, err := r.Reconcile(ctx, request); err != nil {
					t.Fatal(err)
				}
			} else if !tc.wantJob && updated.Status != nil {
				t.Fatalf("waiting or canceled preflight changed status: %+v", updated.Status)
			}
			select {
			case extra := <-recorder.Events:
				t.Fatalf("unexpected event %q", extra)
			default:
			}
			if metricValue(t, localmetrics.MetricMustGatherErrors)-errorsBefore != wantFailures ||
				metricValue(t, localmetrics.MetricMustGatherValidationErrors)-validationBefore != wantFailures {
				t.Fatalf("expected each failure counter to increase by %.0f", wantFailures)
			}

			job := &batchv1.Job{}
			err = cl.Get(t.Context(), key, job)
			if !tc.wantJob {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("unexpected Job or read error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.mode == "" {
				uploader := findUploadContainerInJob(t, job)
				if hasCA := slices.Contains(uploader.Args, "--trusted-ca-bundle="+trustedCABundlePath); hasCA != tc.configured {
					t.Fatalf("unexpected configured trust in Job args %q", uploader.Args)
				}
			}
		})
	}
}

func TestTerminalJobCondition(t *testing.T) {
	for _, tc := range []struct {
		name           string
		active, failed int32
		conditions     []batchv1.JobConditionType
		want           batchv1.JobConditionType
	}{
		{name: "active", active: 1, failed: 4},
		{name: "complete", conditions: []batchv1.JobConditionType{batchv1.JobComplete}, want: batchv1.JobComplete},
		{name: "failure target is pending", failed: 4, conditions: []batchv1.JobConditionType{batchv1.JobFailureTarget}},
		{name: "failed takes precedence", failed: 1, conditions: []batchv1.JobConditionType{batchv1.JobFailureTarget, batchv1.JobFailed}, want: batchv1.JobFailed},
		{name: "retry remains", failed: 1},
		{name: "fall back to failed count", failed: 4, want: batchv1.JobFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &batchv1.Job{
				Spec:   batchv1.JobSpec{BackoffLimit: ptr.To[int32](3)},
				Status: batchv1.JobStatus{Active: tc.active, Failed: tc.failed},
			}
			for _, condition := range tc.conditions {
				job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: condition, Status: corev1.ConditionTrue})
			}
			if got := terminalJobCondition(job); got != tc.want {
				t.Fatalf("terminal Job condition = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestReconcileJobFailurePersistsBeforeCountingAndCleanup(t *testing.T) {
	mg := testMustGather("mg-terminal", testCRNamespace, "mg-terminal-uid")
	mg.Finalizers = []string{mustGatherFinalizer}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: mg.Namespace, UID: "job-terminal-uid",
			OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}},
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: testTrustedCAConfigMap, Namespace: mg.Namespace, OwnerReferences: []metav1.OwnerReference{mustGatherOwnerRef(mg)},
	}}
	base, scheme := generateFakeClient(mg, job, cm)
	cleanupErr := errors.New("temporary CA delete failure")
	cl := &interceptClient{
		Client: base,
		status: &failingStatusWriter{},
		onDelete: func(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return cleanupErr
			}
			return nil
		},
	}
	recorder := record.NewFakeRecorder(4)
	r := &MustGatherReconciler{
		ReconcilerBase:     util.NewReconcilerBase(cl, scheme, nil, recorder, base),
		OperatorNamespace:  testOperatorNamespace,
		TrustedCAConfigMap: testTrustedCAConfigMap,
	}
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mg)}
	errorsBefore := metricValue(t, localmetrics.MetricMustGatherErrors)
	validationBefore := metricValue(t, localmetrics.MetricMustGatherValidationErrors)

	if _, err := r.Reconcile(t.Context(), request); err == nil {
		t.Fatal("expected terminal status write to fail")
	}
	if metricValue(t, localmetrics.MetricMustGatherErrors) != errorsBefore || len(recorder.Events) != 0 {
		t.Fatal("a rejected terminal status write counted or emitted a failure")
	}

	cl.status = nil
	if _, err := r.Reconcile(t.Context(), request); !errors.Is(err, cleanupErr) {
		t.Fatalf("expected cleanup to retry after Job deletion, got %v", err)
	}
	cl.onDelete = nil
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatalf("retry cleanup after Job deletion: %v", err)
	}
	if err := base.Get(t.Context(), client.ObjectKeyFromObject(cm), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected the owned CA ConfigMap to be cleaned up, got %v", err)
	}
	if err := base.Get(t.Context(), request.NamespacedName, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no replacement Job, got %v", err)
	}
	if err := base.Get(t.Context(), request.NamespacedName, mg); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(mg.GetConditions(), "ReconcileError")
	if condition == nil || condition.Reason != "JobFailed" || !ptr.Deref(mg.Status.Completed, false) {
		t.Fatalf("expected persisted Job failure after cleanup, got %+v", mg.Status)
	}
	if len(recorder.Events) != 1 || metricValue(t, localmetrics.MetricMustGatherErrors)-errorsBefore != 1 ||
		metricValue(t, localmetrics.MetricMustGatherValidationErrors) != validationBefore {
		t.Fatal("expected one Job failure event and error count across attempts")
	}
}

func TestReconcilePreservesCompletedStatus(t *testing.T) {
	mg := createMustGatherObjectWithoutUploadTarget()
	mg.Finalizers = []string{mustGatherFinalizer}
	mg.Spec.ServiceAccountName = "operator"
	cache, scheme := generateFakeClient(mg.DeepCopy())
	mg.Status = &mustgatherv1.MustGatherStatus{
		Status:    ptr.To("Failed"),
		Completed: ptr.To(true),
		Reason:    ptr.To("historical validation failure"),
		Conditions: []metav1.Condition{{
			Type: "ReconcileError", Status: metav1.ConditionTrue, Reason: "ValidationFailed",
		}},
	}
	apiReader, _ := generateFakeClient(mg)
	recorder := record.NewFakeRecorder(4)
	cl := interceptClient{Client: cache, status: &failingStatusWriter{}}
	r := &MustGatherReconciler{
		ReconcilerBase:             util.NewReconcilerBase(cl, scheme, nil, recorder, apiReader),
		OperatorNamespace:          mg.Namespace,
		OperatorServiceAccountName: mg.Spec.ServiceAccountName,
	}
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mg)}
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if len(recorder.Events) != 0 {
		t.Fatal("completed MustGather was revalidated")
	}
}

func TestReconcileCountsOnlyCreatedJobs(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "test-operator-image")
	for _, alreadyExists := range []bool{false, true} {
		mg := createMustGatherObjectWithoutUploadTarget()
		mg.Spec.ServiceAccountName = "default"
		mg.Finalizers = []string{mustGatherFinalizer}
		base, scheme := generateFakeClient(mg, createServiceAccountObject())
		cl := interceptClient{
			Client: base,
			onCreate: func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
				if _, isJob := obj.(*batchv1.Job); alreadyExists && isJob {
					return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName())
				}
				return nil
			},
		}
		r := &MustGatherReconciler{
			ReconcilerBase:         util.NewReconcilerBase(cl, scheme, nil, record.NewFakeRecorder(4), nil),
			DefaultMustGatherImage: "test-gather-image",
		}
		before := metricValue(t, localmetrics.MetricMustGatherTotal)
		key := client.ObjectKeyFromObject(mg)
		result, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
		if err != nil {
			t.Fatal(err)
		}
		want := float64(1)
		if alreadyExists {
			want = 0
			updated := &mustgatherv1.MustGather{}
			if err := base.Get(t.Context(), key, updated); err != nil {
				t.Fatal(err)
			}
			if result.RequeueAfter <= 0 || updated.Status != nil {
				t.Fatalf("expected a retry without writing status for an existing Job, got %+v and %+v", result, updated.Status)
			}
		}
		if got := metricValue(t, localmetrics.MetricMustGatherTotal) - before; got != want {
			t.Fatalf("Job creation counter increased by %.0f, want %.0f (AlreadyExists = %t)", got, want, alreadyExists)
		}
	}
}

func metricValue(t *testing.T, counter prometheus.Counter) float64 {
	t.Helper()
	var metric dto.Metric
	if err := counter.Write(&metric); err != nil {
		t.Fatal(err)
	}
	return metric.GetCounter().GetValue()
}

func Test_buildJobFailureReason(t *testing.T) {
	s := scheme.Scheme
	utilruntime.Must(mustgatherv1.SchemeBuilder.AddToScheme(s))
	utilruntime.Must(corev1.SchemeBuilder.AddToScheme(s))
	utilruntime.Must(batchv1.SchemeBuilder.AddToScheme(s))

	tests := []struct {
		name       string
		pods       []corev1.Pod
		listErr    error
		wantReason string
	}{
		{
			name:       "no pods returns fallback",
			pods:       nil,
			wantReason: "MustGather Job pods failed",
		},
		{
			name: "gather timeout exit 124",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 124}}},
					{Name: uploadContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
				}},
			}},
			wantReason: "gather timed out (exit code 124)",
		},
		{
			name: "gather timeout exit 137",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}},
				}},
			}},
			wantReason: "gather timed out (exit code 137)",
		},
		{
			name: "gather OOMKilled exit 137",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}},
				}},
			}},
			wantReason: "gather failed (exit code 137)",
		},
		{
			name: "gather failed exit 1",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
				}},
			}},
			wantReason: "gather failed (exit code 1)",
		},
		{
			name: "gather failure wins even when upload status comes first",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: uploadContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
					{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 42}}},
				}},
			}},
			wantReason: "gather failed (exit code 42)",
		},
		{
			name: "upload failed with gather success",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
					{Name: uploadContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
				}},
			}},
			wantReason: "upload failed (exit code 1)",
		},
		{
			name: "no terminated containers returns fallback",
			pods: []corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
					{Name: gatherContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				}},
			}},
			wantReason: "MustGather Job pods failed",
		},
		{
			name: "newest matching Job Pod supplies failure reason",
			pods: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}, CreationTimestamp: metav1.NewTime(time.Unix(1, 0))},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
						{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 42}}},
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "ns", Labels: map[string]string{"job-name": "test-job"}, CreationTimestamp: metav1.NewTime(time.Unix(2, 0))},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
						{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
						{Name: uploadContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 7}}},
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "different-job", Namespace: "ns", Labels: map[string]string{"job-name": "other-job"}, CreationTimestamp: metav1.NewTime(time.Unix(3, 0))},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
						{Name: gatherContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 99}}},
					}},
				},
			},
			wantReason: "upload failed (exit code 7)",
		},
		{
			name:       "Pod list error returns fallback",
			listErr:    errors.New("Pod list unavailable"),
			wantReason: "MustGather Job pods failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := make([]client.Object, 0, len(tt.pods))
			for i := range tt.pods {
				objects = append(objects, &tt.pods[i])
			}
			var cl client.Client = fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
			if tt.listErr != nil {
				cl = interceptClient{Client: cl, onList: func(context.Context, client.ObjectList, ...client.ListOption) error {
					return tt.listErr
				}}
			}
			r := &MustGatherReconciler{
				ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
			}
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "ns"},
			}
			logger := logf.Log.WithName("test")
			got := r.buildJobFailureReason(context.Background(), logger, job)
			if got != tt.wantReason {
				t.Errorf("buildJobFailureReason() = %q, want %q", got, tt.wantReason)
			}
		})
	}
}

// TestReconcileSetsObservedGeneration covers the status writes that end a
// reconcile: the success path (Job created), the terminal validation failure
// path, and the Job completion path. Each must persist
// status.observedGeneration from metadata.generation.
func TestReconcileSetsObservedGeneration(t *testing.T) {
	const (
		name      = "example-mustgather"
		namespace = "ns"
		gen       = int64(4)
	)

	newMustGather := func() *mustgatherv1.MustGather {
		return &mustgatherv1.MustGather{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  namespace,
				Generation: gen,
				Finalizers: []string{mustGatherFinalizer},
			},
			Spec: mustgatherv1.MustGatherSpec{ServiceAccountName: "default"},
		}
	}
	serviceAccount := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: namespace},
	}

	tests := []struct {
		name        string
		objects     func() []client.Object
		expectError bool
	}{
		{
			name: "job_created_success_path",
			objects: func() []client.Object {
				return []client.Object{newMustGather(), serviceAccount.DeepCopy()}
			},
		},
		{
			name: "validation_failure_path",
			objects: func() []client.Object {
				// No ServiceAccount: terminal validation failure.
				return []client.Object{newMustGather()}
			},
		},
		{
			name: "job_completion_path",
			objects: func() []client.Object {
				mg := newMustGather()
				job := &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
					Status:     batchv1.JobStatus{Succeeded: 1},
				}
				return []client.Object{mg, serviceAccount.DeepCopy(), job}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPERATOR_IMAGE", "img")
			t.Setenv("DEFAULT_MUST_GATHER_IMAGE", "gather:test")

			r := newTestReconciler(t, tt.objects(), interceptClient{})
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: namespace}}
			if _, err := r.Reconcile(context.TODO(), req); (err != nil) != tt.expectError {
				t.Fatalf("Reconcile() error = %v, expectError %v", err, tt.expectError)
			}

			out := &mustgatherv1.MustGather{}
			if err := r.GetClient().Get(context.TODO(), req.NamespacedName, out); err != nil {
				t.Fatal(err)
			}
			if out.Status == nil || out.Status.ObservedGeneration == nil {
				t.Fatalf("status.observedGeneration not set, status = %#v", out.Status)
			}
			if *out.Status.ObservedGeneration != gen {
				t.Fatalf("status.observedGeneration = %d, want %d", *out.Status.ObservedGeneration, gen)
			}
		})
	}
}

func newTestReconciler(t *testing.T, objects []client.Object, interceptor interceptClient) *MustGatherReconciler {
	t.Helper()
	s := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{scheme.AddToScheme, configv1.AddToScheme, mustgatherv1.AddToScheme, mustgatherv1alpha1.AddToScheme} {
		if err := register(s); err != nil {
			t.Fatal(err)
		}
	}
	interceptor.Client = fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1.MustGather{}).Build()
	return &MustGatherReconciler{
		ReconcilerBase:         util.NewReconcilerBase(interceptor, s, &rest.Config{}, record.NewFakeRecorder(100), nil),
		DefaultMustGatherImage: "gather:test", OperatorNamespace: "operator", OperatorServiceAccountName: "operator",
	}
}
