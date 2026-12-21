package mustgather

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1"
	"github.com/redhat-cop/operator-utils/pkg/util"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"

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
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: targetNamespace},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "case-management-creds"},
							},
						},
					},
				}
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "case-management-creds", Namespace: targetNamespace}}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: targetNamespace, UID: "user-123"}}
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
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace},
					Spec:       mustgatherv1alpha1.MustGatherSpec{},
				}
				return []client.Object{mg}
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
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace},
					Spec:       mustgatherv1alpha1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: targetNamespace, UID: "u"}}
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
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "mg", Namespace: targetNamespace},
					Spec:       mustgatherv1alpha1.MustGatherSpec{},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: targetNamespace, UID: "u"}}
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
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup scheme
			s := runtime.NewScheme()
			_ = corev1.AddToScheme(s)
			_ = batchv1.AddToScheme(s)
			_ = mustgatherv1alpha1.AddToScheme(s)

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
			r := &MustGatherReconciler{ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil)}

			// Get the MustGather object for the test
			var mg *mustgatherv1alpha1.MustGather
			for _, obj := range objects {
				if mgObj, ok := obj.(*mustgatherv1alpha1.MustGather); ok {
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

func TestReconcile(t *testing.T) {
	const operatorNs = "must-gather-operator"

	tests := []struct {
		name           string
		setupEnv       func(t *testing.T)
		setupObjects   func() []client.Object
		interceptors   func() interceptClient
		expectError    bool
		expectResult   reconcile.Result
		postTestChecks func(t *testing.T, cl client.Client)
	}{
		{
			name:     "reconcile_mustgather_not_found_returns_empty_result",
			setupEnv: func(t *testing.T) {},
			setupObjects: func() []client.Object {
				return []client.Object{}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name:     "reconcile_mustgather_get_error_returns_error",
			setupEnv: func(t *testing.T) {},
			setupObjects: func() []client.Object {
				return []client.Object{}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onGet: func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
						if _, ok := obj.(*mustgatherv1alpha1.MustGather); ok {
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"}}
				return []client.Object{mg}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name:     "reconcile_initialize_mustgather_update_fails",
			setupEnv: func(t *testing.T) {},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"}}
				return []client.Object{mg}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onUpdate: func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*mustgatherv1alpha1.MustGather); ok {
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
			setupEnv: func(t *testing.T) {
			},
			setupObjects: func() []client.Object {
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: operatorNs}}
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{
						Name: "example-mustgather", Namespace: operatorNs,
						Finalizers:        []string{mustGatherFinalizer},
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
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
				out := &mustgatherv1alpha1.MustGather{}
				_ = cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: operatorNs}, out)
				if contains(out.GetFinalizers(), mustGatherFinalizer) {
					t.Fatalf("expected finalizer removed")
				}
			},
		},
		{
			name: "reconcile_deletion_cleanup_resources_returns_error",
			setupEnv: func(t *testing.T) {
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{
						Name: "example-mustgather", Namespace: operatorNs,
						Finalizers:        []string{mustGatherFinalizer},
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "s"},
							},
						},
					},
				}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: operatorNs, UID: "user-123"}}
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
			name:     "reconcile_job_template_env_missing_returns_error",
			setupEnv: func(t *testing.T) {},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				return []client.Object{mg}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_not_found_no_upload_target_creates_job_successfully",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
					},
				}
				return []client.Object{mg}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_not_found_creates_job_successfully",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
							},
						},
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "ns"}, Data: map[string][]byte{"username": []byte("user"), "password": []byte("pass")}}
				cv := &configv1.ClusterVersion{
					ObjectMeta: metav1.ObjectMeta{Name: "version"},
					Status: configv1.ClusterVersionStatus{
						History: []configv1.UpdateHistory{{State: "Completed", Version: "1.2.3"}},
					},
				}
				return []client.Object{mg, userSecret, cv}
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
			name: "reconcile_job_not_found_user_secret_not_found_calls_manage_error",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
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
				return []client.Object{mg, cv}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  true,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				// Verify the MustGather status was updated with error condition
				out := &mustgatherv1alpha1.MustGather{}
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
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
				return []client.Object{mg, cv}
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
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
				return []client.Object{mg, userSecret, cv, job}
			},
			interceptors:   func() interceptClient { return interceptClient{} },
			expectError:    false,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_succeeded_retain_resources_no_cleanup",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "sec"},
							},
						},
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_NAMESPACE", "bar")
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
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
				return []client.Object{mg, cv, job}
			},
			interceptors: func() interceptClient { return interceptClient{} },
			expectError:  false,
			expectResult: reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {
				out := &mustgatherv1alpha1.MustGather{}
				if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}, out); getErr != nil {
					t.Fatalf("failed to get mustgather: %v", getErr)
				}
				if !out.Status.Completed || out.Status.Status != "Failed" || out.Status.Reason != "MustGather Job pods failed" {
					t.Fatalf("unexpected status after failed without cleanup: %+v", out.Status)
				}
			},
		},
		{
			name: "reconcile_job_succeeded_status_update_fails",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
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
			name:     "reconcile_deletion_finalizer_removal_update_fails",
			setupEnv: func(t *testing.T) {},
			setupObjects: func() []client.Object {
				operatorNs := "must-gather-operator"
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: operatorNs}}
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{
						Name: "must-gather", Namespace: operatorNs,
						Finalizers:        []string{mustGatherFinalizer},
						DeletionTimestamp: &metav1.Time{Time: time.Now()},
					},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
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
						if mgObj, ok := obj.(*mustgatherv1alpha1.MustGather); ok {
							updateCount++
							// Fail the update when removing finalizer (after cleanup is done)
							if updateCount > 0 && !contains(mgObj.GetFinalizers(), mustGatherFinalizer) {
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
			name:     "reconcile_add_finalizer_fails",
			setupEnv: func(t *testing.T) {},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns"},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default", // Pre-initialized to skip IsInitialized update
					},
				}
				return []client.Object{mg}
			},
			interceptors: func() interceptClient {
				return interceptClient{
					onUpdate: func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
						if mgObj, ok := obj.(*mustgatherv1alpha1.MustGather); ok {
							// Fail when trying to add the finalizer (when finalizer is present in the object)
							if contains(mgObj.GetFinalizers(), mustGatherFinalizer) {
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: operatorNs, Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
								CaseID:                         "12345678",
								CaseManagementAccountSecretRef: corev1.LocalObjectReference{Name: "secret"},
							},
						},
					},
				}
				userSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: operatorNs}, Data: map[string][]byte{"username": []byte("user"), "password": []byte("pass")}}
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
			expectError:    true,
			expectResult:   reconcile.Result{},
			postTestChecks: func(t *testing.T, cl client.Client) {},
		},
		{
			name: "reconcile_job_lookup_error_non_notfound",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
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
				return []client.Object{mg, userSecret, cv}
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
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				mg := &mustgatherv1alpha1.MustGather{
					ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: "ns", Finalizers: []string{mustGatherFinalizer}},
					Spec: mustgatherv1alpha1.MustGatherSpec{
						ServiceAccountName: "default",
						UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
							Type: mustgatherv1alpha1.UploadTypeSFTP,
							SFTP: &mustgatherv1alpha1.SFTPSpec{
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
				return []client.Object{mg, userSecret, cv}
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
			name: "reconcile_sftp_host_rejected_by_mustgatherpolicy_allowlist",
			setupEnv: func(t *testing.T) {
				t.Setenv("OPERATOR_IMAGE", "img")
			},
			setupObjects: func() []client.Object {
				return sftpAllowlistObjects("ns", "disallowed.sftp.example.com", allowSFTPHosts(defaultSFTPHost))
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
				return sftpAllowlistObjects("ns", "sftp.example.com", allowSFTPHosts(defaultSFTPHost, "sftp.example.com"))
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
				return sftpAllowlistObjects("ns", "", allowSFTPHosts(defaultSFTPHost))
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
				return sftpAllowlistObjects("ns", "sftp.example.com", nil)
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
				return sftpAllowlistObjects("ns", "sftp.example.com", policy)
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
				return sftpAllowlistObjects("ns", "sftp.example.com", nil)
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
			// Setup environment
			tt.setupEnv(t)

			// Setup scheme
			s := runtime.NewScheme()
			_ = corev1.AddToScheme(s)
			_ = batchv1.AddToScheme(s)
			_ = mustgatherv1alpha1.AddToScheme(s)
			_ = configv1.AddToScheme(s)

			// Setup objects and client
			objects := tt.setupObjects()
			base := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1alpha1.MustGather{}).Build()

			// Setup interceptor if needed
			interceptor := tt.interceptors()
			var cl client.Client = base
			if interceptor.onGet != nil || interceptor.onList != nil || interceptor.onDelete != nil || interceptor.onUpdate != nil || interceptor.onCreate != nil || interceptor.status != nil {
				interceptor.Client = base
				cl = interceptor
			}

			// Create reconciler
			r := &MustGatherReconciler{ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil)}

			// Determine request based on test objects
			var req reconcile.Request
			for _, obj := range objects {
				if mgObj, ok := obj.(*mustgatherv1alpha1.MustGather); ok {
					req = reconcile.Request{NamespacedName: types.NamespacedName{Name: mgObj.Name, Namespace: mgObj.Namespace}}
					break
				}
			}
			// Default request if no MustGather object found
			if req.Name == "" {
				req = reconcile.Request{NamespacedName: types.NamespacedName{Name: "x", Namespace: "y"}}
			}

			// Execute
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
	t.Setenv("OPERATOR_IMAGE", "test-image")

	objs := []runtime.Object{
		mgObj,
		secObj,
	}
	cl, s := generateFakeClient(objs...)
	eventRec := &record.FakeRecorder{}
	var cfg *rest.Config

	r := MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(cl, s, cfg, eventRec, nil),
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
		mustGather            *mustgatherv1alpha1.MustGather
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
			t.Setenv("OPERATOR_IMAGE", "test-image")
			secObj := createMustGatherSecretObject()
			objs := []runtime.Object{tt.mustGather, secObj}
			cl, s := generateFakeClient(objs...)
			eventRec := &record.FakeRecorder{}
			var cfg *rest.Config

			r := MustGatherReconciler{
				ReconcilerBase: util.NewReconcilerBase(cl, s, cfg, eventRec, nil),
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

			job, err := r.getJobFromInstance(context.TODO(), tt.mustGather)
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

func createMustGatherObject() *mustgatherv1alpha1.MustGather {
	return &mustgatherv1alpha1.MustGather{
		TypeMeta: metav1.TypeMeta{
			Kind: "MustGather",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-mustgather",
			Namespace: "openshift-must-gather-operator",
		},
		Spec: mustgatherv1alpha1.MustGatherSpec{},
	}
}

func createMustGatherObjectWithUploadTarget() *mustgatherv1alpha1.MustGather {
	mg := createMustGatherObject()
	mg.Spec.UploadTarget = &mustgatherv1alpha1.UploadTargetSpec{
		Type: mustgatherv1alpha1.UploadTypeSFTP,
		SFTP: &mustgatherv1alpha1.SFTPSpec{
			CaseID: "01234567",
			CaseManagementAccountSecretRef: corev1.LocalObjectReference{
				Name: "case-management-creds",
			},
			InternalUser: true,
			Host:         "sftp.example.com",
		},
	}
	return mg
}

func createMustGatherObjectWithoutUploadTarget() *mustgatherv1alpha1.MustGather {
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

func generateFakeClient(objs ...runtime.Object) (client.Client, *runtime.Scheme) {
	s := scheme.Scheme
	_ = mustgatherv1alpha1.AddToScheme(s)
	cl := fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(objs...).WithStatusSubresource(&mustgatherv1alpha1.MustGather{}).Build()
	return cl, s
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

func sftpAllowlistObjects(namespace string, host string, policy *mustgatherv1alpha1.MustGatherPolicy) []client.Object {
	mg := &mustgatherv1alpha1.MustGather{
		ObjectMeta: metav1.ObjectMeta{Name: "example-mustgather", Namespace: namespace, Finalizers: []string{mustGatherFinalizer}},
		Spec: mustgatherv1alpha1.MustGatherSpec{
			ServiceAccountName: "default",
			UploadTarget: &mustgatherv1alpha1.UploadTargetSpec{
				Type: mustgatherv1alpha1.UploadTypeSFTP,
				SFTP: &mustgatherv1alpha1.SFTPSpec{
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
	out := &mustgatherv1alpha1.MustGather{}
	if getErr := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: namespace}, out); getErr != nil {
		t.Fatalf("failed to get mustgather: %v", getErr)
	}
	if out.Status.Status != "Failed" {
		t.Fatalf("expected status Failed, got %s", out.Status.Status)
	}
	if !out.Status.Completed {
		t.Fatalf("expected Completed to be true")
	}
	if !strings.Contains(out.Status.Reason, ValidationSFTPHostAllowlist) {
		t.Fatalf("expected reason to mention allowlist validation, got %q", out.Status.Reason)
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
	if err := batchv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := mustgatherv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}

	policy := allowSFTPHosts(defaultSFTPHost, "sftp.example.com")
	policy.Generation = 3
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(sftpAllowlistObjects("ns", "sftp.example.com", policy)...).WithStatusSubresource(&mustgatherv1alpha1.MustGather{}).Build()

	r := &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
	}
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}}
	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	assertInheritedPolicy(t, cl, "ns", true)

	stored := &mustgatherv1alpha1.MustGather{}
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
	out := &mustgatherv1alpha1.MustGather{}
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

	newReconciler := func(t *testing.T, objects []client.Object) (client.Client, *MustGatherReconciler) {
		t.Helper()
		s := runtime.NewScheme()
		for _, add := range []func(*runtime.Scheme) error{
			corev1.AddToScheme,
			batchv1.AddToScheme,
			mustgatherv1alpha1.AddToScheme,
			configv1.AddToScheme,
		} {
			if err := add(s); err != nil {
				t.Fatal(err)
			}
		}
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1alpha1.MustGather{}).Build()
		r := &MustGatherReconciler{
			ReconcilerBase: util.NewReconcilerBase(cl, s, &rest.Config{}, &record.FakeRecorder{}, nil),
		}
		return cl, r
	}

	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "example-mustgather", Namespace: "ns"}}

	t.Run("deleted policy is cleared when the job is computed", func(t *testing.T) {
		policy := allowSFTPHosts(defaultSFTPHost)
		policy.Generation = 3
		objects := sftpAllowlistObjects("ns", "", policy)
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
		objects := sftpAllowlistObjects("ns", "", policy)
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
	out := &mustgatherv1alpha1.MustGather{}
	if err := cl.Get(context.TODO(), types.NamespacedName{Name: "example-mustgather", Namespace: namespace}, out); err != nil {
		t.Fatalf("failed to get mustgather: %v", err)
	}
	got := out.Status.InheritsPolicy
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

func newTestReconciler(t *testing.T, objects []client.Object, interceptor interceptClient) *MustGatherReconciler {
	t.Helper()
	s := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{scheme.AddToScheme, configv1.AddToScheme, mustgatherv1alpha1.AddToScheme} {
		if err := register(s); err != nil {
			t.Fatal(err)
		}
	}
	interceptor.Client = fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).WithStatusSubresource(&mustgatherv1alpha1.MustGather{}).Build()
	return &MustGatherReconciler{
		ReconcilerBase: util.NewReconcilerBase(interceptor, s, &rest.Config{}, record.NewFakeRecorder(100), nil),
	}
}

func TestSFTPCredentialValidation(t *testing.T) {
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
			objects := sftpAllowlistObjects("ns", "sftp.access.redhat.com", nil)
			mg := objects[0].(*mustgatherv1alpha1.MustGather)
			objects[1].(*corev1.Secret).Data = tc.data
			r := newTestReconciler(t, objects, interceptClient{})
			key := client.ObjectKeyFromObject(mg)
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := r.GetClient().Get(ctx, key, mg); err != nil {
				t.Fatal(err)
			}
			s := mg.Status
			want := "missing required field '" + tc.field + "'"
			if !s.Completed || s.Status != "Failed" || !strings.Contains(s.Reason, want) || strings.Contains(s.Reason, "secret-value") {
				t.Fatalf("unexpected status %+v", s)
			}
			if len(s.Conditions) != 1 || s.Conditions[0].Reason != "ValidationFailed" || s.Conditions[0].Message != s.Reason {
				t.Fatalf("unexpected conditions %+v", s.Conditions)
			}
			if err := r.GetClient().Get(ctx, key, &batchv1.Job{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected no Job, got %v", err)
			}
		})
	}
}

func TestSFTPValidationFailures(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "img")
	for _, field := range []string{"username", "password", "policy"} {
		t.Run(field, func(t *testing.T) {
			ctx := context.Background()
			policy := allowSFTPHosts("allowed.invalid")
			policy.Generation = 2
			objects := sftpAllowlistObjects("ns", "allowed.invalid", policy)
			mg := objects[0].(*mustgatherv1alpha1.MustGather)
			mg.Generation = 4
			secret := objects[1].(*corev1.Secret)
			if field == "policy" {
				policy.Spec.UploadTargets.SFTP.AllowedHosts = []string{"other.invalid"}
			} else {
				secret.Data[field] = nil
			}
			r := newTestReconciler(t, objects, interceptClient{onGet: func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
				if _, ok := obj.(*corev1.Secret); ok && field == "policy" {
					t.Fatal("read credentials before rejecting host")
				}
				return nil
			}})
			cl := r.GetClient()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mg)}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			stored := &mustgatherv1alpha1.MustGather{}
			if err := cl.Get(ctx, req.NamespacedName, stored); err != nil {
				t.Fatal(err)
			}
			s := stored.Status
			if !s.Completed || s.Status != "Failed" || !strings.Contains(strings.ToLower(s.Reason), field) || s.ObservedGeneration == nil || *s.ObservedGeneration != 4 || s.InheritsPolicy == nil || s.InheritsPolicy.ObservedGeneration == nil || *s.InheritsPolicy.ObservedGeneration != 2 {
				t.Fatalf("unexpected status %+v", s)
			}
			if err := cl.Get(ctx, req.NamespacedName, &batchv1.Job{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected no Job, got %v", err)
			}
		})
	}
}

func TestObservedGenerationAcrossJobStates(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "img")
	for name, status := range map[string]*batchv1.JobStatus{
		"create": nil, "active": {Active: 1}, "success": {Succeeded: 1}, "failure": {Failed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			mg := &mustgatherv1alpha1.MustGather{ObjectMeta: metav1.ObjectMeta{Name: "gather", Namespace: "ns", Generation: 4}, Spec: mustgatherv1alpha1.MustGatherSpec{RetainResourcesOnCompletion: ToPtr(true)}}
			objects := []client.Object{mg}
			if status != nil {
				objects = append(objects, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: mg.Name, Namespace: mg.Namespace}, Status: *status})
			}
			r := newTestReconciler(t, objects, interceptClient{})
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mg)}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			stored := &mustgatherv1alpha1.MustGather{}
			if err := r.GetClient().Get(ctx, req.NamespacedName, stored); err != nil {
				t.Fatal(err)
			}
			if got := stored.Status.ObservedGeneration; got == nil || *got != 4 {
				t.Fatalf("missing or wrong generation in %+v", stored.Status)
			}
		})
	}
}

func TestPolicyReadFailureStopsUpload(t *testing.T) {
	t.Setenv("OPERATOR_IMAGE", "img")
	ctx := context.Background()
	objects := sftpAllowlistObjects("ns", "allowed.invalid", nil)
	failure := apierrors.NewForbidden(schema.GroupResource{Group: "operator.openshift.io", Resource: "mustgatherpolicies"}, "cluster", errors.New("denied"))
	r := newTestReconciler(t, objects, interceptClient{onGet: func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
		switch obj.(type) {
		case *mustgatherv1alpha1.MustGatherPolicy:
			return failure
		case *corev1.Secret:
			t.Fatal("read credentials after policy lookup failure")
		}
		return nil
	}})
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(objects[0])}
	if _, err := r.Reconcile(ctx, req); !apierrors.IsForbidden(err) {
		t.Fatalf("expected forbidden, got %v", err)
	}
	if err := r.GetClient().Get(ctx, req.NamespacedName, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no Job, got %v", err)
	}
}
