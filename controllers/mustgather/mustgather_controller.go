/*
Copyright 2022.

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
	goerror "errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	imagev1 "github.com/openshift/api/image/v1"
	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	"github.com/openshift/must-gather-operator/pkg/localmetrics"
	"github.com/openshift/must-gather-operator/pkg/mustgatherutil"
	"github.com/openshift/must-gather-operator/pkg/sftptransport"
	"github.com/redhat-cop/operator-utils/pkg/util"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	ControllerName = "mustgather-controller"

	// default namespace is always present
	DefaultMustGatherNamespace = "default"
)

var log = logf.Log.WithName(ControllerName)

// blank assignment to verify that MustGatherReconciler implements reconcile.Reconciler
var _ reconcile.Reconciler = &MustGatherReconciler{}

// MustGatherReconciler reconciles a MustGather object
type MustGatherReconciler struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	util.ReconcilerBase
	// TrustedCAConfigMap is the name of the ConfigMap containing the trusted CA certificate bundle
	TrustedCAConfigMap string
	// OperatorNamespace is the namespace where the operator is running
	OperatorNamespace string
	// DefaultMustGatherImage is the default must-gather image
	DefaultMustGatherImage string
	// OperatorServiceAccountName is the SA the operator pod runs as, discovered at startup
	OperatorServiceAccountName string
}

const (
	mustGatherFinalizer       = "finalizer.mustgathers.operator.openshift.io"
	preflightValidationFailed = "PreflightValidationFailed"
	jobFailed                 = "JobFailed"
)

var errImageValidation = goerror.New("image validation failed")

//+kubebuilder:rbac:groups=operator.openshift.io,resources=mustgathers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=operator.openshift.io,resources=mustgathers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=operator.openshift.io,resources=mustgathers/finalizers,verbs=update
//+kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions,verbs=get;list;watch
//+kubebuilder:rbac:groups=batch,resources=jobs;jobs/finalizers,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;create
//+kubebuilder:rbac:groups=apps,resources=deployments;daemonsets;replicasets;statefulsets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=apps,resources=deployments/finalizers,verbs=update
//+kubebuilder:rbac:groups=image.openshift.io,resources=imagestreams,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods;services;services/finalizers;endpoints;persistentvolumeclaims;events;configmaps;secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;delete
// ServiceAccount read access needed for pre-flight validation before Job creation
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies,verbs=create
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies,resourceNames=block-mustgather-restricted-namespaces;protect-must-gather-default-networkpolicy,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicybindings,verbs=create
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicybindings,resourceNames=block-mustgather-restricted-namespaces;protect-must-gather-default-networkpolicy,verbs=get;list;watch;update;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the MustGather object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.11.2/pkg/reconcile
func (r *MustGatherReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	reqLogger := log.WithValues("Request.Namespace", request.Namespace, "Request.Name", request.Name)
	reqLogger.Info("Reconciling MustGather")

	// The Job cache can reflect cleanup before the MustGather cache sees completion.
	reader := r.GetAPIReader()
	if reader == nil {
		reader = r.GetClient()
	}
	instance := &mustgatherv1.MustGather{}
	err := reader.Get(ctx, request.NamespacedName, instance)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return reconcile.Result{}, nil
		}
		// Error reading the object - requeue the request.
		return reconcile.Result{}, err
	}

	// Check if the MustGather instance is marked to be deleted, which is
	// indicated by the deletion timestamp being set.
	isMustGatherMarkedToBeDeleted := instance.GetDeletionTimestamp() != nil
	if isMustGatherMarkedToBeDeleted {
		reqLogger.Info("mustgather instance is marked for deletion")
		if slices.Contains(instance.GetFinalizers(), mustGatherFinalizer) {
			// Run finalization logic for mustGatherFinalizer. If the
			// finalization logic fails, don't remove the finalizer so
			// that we can retry during the next reconciliation.

			// Clean up resources if RetainResourcesOnCompletion is false (default behavior)
			if instance.Spec.RetainResourcesOnCompletion == nil || !*instance.Spec.RetainResourcesOnCompletion {
				reqLogger.V(4).Info("running finalization logic for mustGatherFinalizer")
				err := r.cleanupMustGatherResources(ctx, reqLogger, instance)
				if err != nil {
					reqLogger.Error(err, "failed to cleanup MustGather resources during deletion")
					return reconcile.Result{}, err
				}
			}

			// Remove mustGatherFinalizer. Once all finalizers have been
			// removed, the object will be deleted.
			instance.SetFinalizers(slices.DeleteFunc(instance.GetFinalizers(), func(s string) bool {
				return s == mustGatherFinalizer
			}))
			err := r.GetClient().Update(ctx, instance)
			if err != nil {
				return r.ManageError(ctx, instance, err)
			}
		}
		return reconcile.Result{}, nil
	}

	setObservedGeneration(instance)

	// Resource events can retry cleanup of a completed CR.
	if ptr.Deref(instance.Status.Completed, false) {
		return r.cleanupCompletedMustGather(ctx, reqLogger, instance)
	}

	// Add finalizer for this CR
	if !slices.Contains(instance.GetFinalizers(), mustGatherFinalizer) {
		return reconcile.Result{}, r.addFinalizer(ctx, reqLogger, instance)
	}

	// Reject the operator's own service account before any other validation.
	// This runs on every reconcile (even if a Job already exists) so that
	// pre-existing CRs created before this check was introduced are flagged.
	saName := instance.Spec.ServiceAccountName

	if instance.Namespace == r.OperatorNamespace && saName == r.OperatorServiceAccountName {
		validationErr := fmt.Errorf("serviceAccountName %q is not allowed in namespace %q: the operator's own service account cannot be used for must-gather jobs", saName, instance.Namespace)
		reqLogger.Error(validationErr, "operator service account usage rejected", "name", saName, "namespace", instance.Namespace, "operatorNamespace", r.OperatorNamespace)
		return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationServiceAccount, validationErr)
	}

	existingJob := &batchv1.Job{}
	err = r.GetClient().Get(ctx, types.NamespacedName{
		Name:      instance.Name,
		Namespace: instance.Namespace,
	}, existingJob)

	jobMissing := errors.IsNotFound(err)
	if err != nil && !jobMissing {
		reqLogger.Error(err, "unable to look up", "job", client.ObjectKeyFromObject(instance))
		return r.ManageError(ctx, instance, err)
	}

	var bundle []byte
	if jobMissing {
		var ready bool
		bundle, ready, err = r.trustedCAForJob(ctx, reqLogger, instance)
		if err != nil {
			return reconcile.Result{}, err
		}
		if !ready {
			reqLogger.V(4).Info("Waiting for configured trusted CA bundle")
			return reconcile.Result{RequeueAfter: trustedCARequeueDelay}, nil
		}
		if _, err := sftptransport.ProxyRoots(bundle); err != nil {
			reqLogger.Error(err, "Trusted CA validation failed")
			return r.setValidationFailureStatus(ctx, reqLogger, instance, "trusted CA", err)
		}
	}

	// Install policies before a new Job and repair drift for existing Jobs.
	if err := r.reconcileNetworkPolicies(ctx, instance); err != nil {
		if goerror.Is(err, errSFTPPolicyInput) {
			return r.setValidationFailureStatus(ctx, reqLogger, instance, ProtocolSFTP, err)
		}
		return r.ManageError(ctx, instance, err)
	}

	if jobMissing {
		if cmName := getObfuscateConfigMapRefName(instance.Spec.Obfuscate); cmName != "" {
			cm := &corev1.ConfigMap{}
			if err := r.GetClient().Get(ctx, types.NamespacedName{
				Name: cmName, Namespace: instance.Namespace,
			}, cm); err != nil {
				reqLogger.Error(err, "obfuscation ConfigMap not found", "configMapName", cmName, "namespace", instance.Namespace)
				return r.ManageError(ctx, instance, fmt.Errorf("obfuscation ConfigMap %q not found in namespace %q: %w", cmName, instance.Namespace, err))
			}
		}

		job, err := r.getJobFromInstance(ctx, reqLogger, instance)
		if err != nil {
			if goerror.Is(err, errImageValidation) {
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationImageStream, err)
			}
			reqLogger.Error(err, "unable to get job from instance", "name", instance.Name, "namespace", instance.Namespace)
			return r.ManageError(ctx, instance, err)
		}

		// Validate that the ServiceAccount exists before creating the Job.
		serviceAccount := &corev1.ServiceAccount{}
		err = r.GetClient().Get(ctx, types.NamespacedName{
			Namespace: instance.Namespace,
			Name:      saName,
		}, serviceAccount)
		if err != nil {
			if errors.IsNotFound(err) {
				reqLogger.Error(err, "service account not found", "name", saName, "namespace", instance.Namespace)
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationServiceAccount, err)
			}

			reqLogger.Error(err, "failed to get service account (transient error, will retry)", "name", saName, "namespace", instance.Namespace)
			return reconcile.Result{Requeue: true}, err
		}

		// look up user secret
		if instance.Spec.UploadTarget != nil && instance.Spec.UploadTarget.SFTP != nil && instance.Spec.UploadTarget.SFTP.CaseManagementAccountSecretRef.Name != "" {
			// Enforce MustGatherPolicy before reading the Secret or dialing SFTP.
			// Read from the API server so a missing CRD returns NoMatch without
			// starting an informer and waiting for its first list.
			policy := &mustgatherv1alpha1.MustGatherPolicy{}
			policyErr := r.mustGatherPolicyReader().Get(ctx, types.NamespacedName{Name: mustGatherPolicyName}, policy)
			if policyErr != nil {
				// NotFound (no object) or NoMatch (CRD/kind not served yet) leaves
				// the allowlist opt-in. Other errors requeue.
				if errors.IsNotFound(policyErr) || apimeta.IsNoMatchError(policyErr) {
					policy = nil
				} else {
					reqLogger.Error(policyErr, "error getting MustGatherPolicy", "name", mustGatherPolicyName)
					return reconcile.Result{Requeue: true}, policyErr
				}
			}
			// Record the MustGatherPolicy this reconcile used for the SFTP Job
			// computation. The status update below persists that same object,
			// including a clear when no policy was used. Reconciles that find
			// the Job already present do not reach here, so they keep the
			// revision recorded for that Job.
			instance.Status.InheritsPolicy = inheritedPolicyFrom(policy)
			effectiveHost := effectiveSFTPHost(instance.Spec.UploadTarget.SFTP)
			if allowlistErr := validateSFTPHostAllowlist(policy, effectiveHost); allowlistErr != nil {
				reqLogger.Error(allowlistErr, "SFTP host allowlist validation failed", "host", effectiveHost)
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationSFTPHostAllowlist, allowlistErr)
			}

			secretName := instance.Spec.UploadTarget.SFTP.CaseManagementAccountSecretRef.Name
			userSecret := &corev1.Secret{}
			err = r.GetClient().Get(ctx, types.NamespacedName{
				Namespace: instance.Namespace,
				Name:      secretName,
			}, userSecret)
			if err != nil {
				if errors.IsNotFound(err) {
					reqLogger.Error(err, "secret not found", "secret", secretName, "namespace", instance.Namespace)
					return r.ManageError(ctx, instance, fmt.Errorf("secret %s not found in namespace %s: Please create the secret referenced by caseManagementAccountSecretRef", secretName, instance.Namespace))
				}
				reqLogger.Error(err, "error getting secret", "secret", secretName)
				return reconcile.Result{Requeue: true}, err
			}

			// Validate and extract required credentials
			username, usernameExists := userSecret.Data["username"]
			password, passwordExists := userSecret.Data["password"]

			if !usernameExists || len(username) == 0 {
				validationErr := fmt.Errorf("sftp credentials secret %q is missing required field 'username'", secretName)
				reqLogger.Error(validationErr, "sftp credential validation failed")
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationSFTPCredentials, validationErr)
			}

			if !passwordExists || len(password) == 0 {
				validationErr := fmt.Errorf("sftp credentials secret %q is missing required field 'password'", secretName)
				reqLogger.Error(validationErr, "sftp credential validation failed")
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationSFTPCredentials, validationErr)
			}

			reqLogger.Info("Validating SFTP credentials before creating must-gather job")
			validationErr := validateSFTPWithRetry(ctx, reqLogger, sftptransport.Config{
				Target:     effectiveHost,
				Username:   string(username),
				Password:   string(password),
				Proxy:      sftptransport.ProxySettingsFromEnv(os.Getenv),
				ProxyCAPEM: bundle,
			})
			if ctx.Err() != nil || goerror.Is(validationErr, context.Canceled) {
				return reconcile.Result{}, nil
			}
			if validationErr != nil {
				reqLogger.Error(validationErr, "SFTP credential validation failed")
				if goerror.Is(validationErr, sftptransport.ErrInvalidProxyURL) {
					return r.setValidationFailureStatus(ctx, reqLogger, instance, "proxy settings", sftptransport.ErrInvalidProxyURL)
				}
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ProtocolSFTP, goerror.New(sftpValidationFailedUserMessage))
			}

			reqLogger.Info("SFTP credentials validated successfully")
		}

		if err := controllerutil.SetControllerReference(instance, job, r.GetScheme()); err != nil {
			return r.ManageError(ctx, instance, fmt.Errorf("set must-gather Job owner: %w", err))
		}
		switch err := r.GetClient().Create(ctx, job); {
		case err == nil:
			localmetrics.MetricMustGatherTotal.Inc()
		case errors.IsAlreadyExists(err):
			// Re-read the Job before writing a policy snapshot for a Job we did not create.
			return reconcile.Result{RequeueAfter: time.Second}, nil
		default:
			// The Job environment and admission errors can contain proxy credentials.
			createErr := goerror.New("unable to create must-gather Job")
			var apiStatus errors.APIStatus
			var statusCode int32
			if goerror.As(err, &apiStatus) {
				statusCode = apiStatus.Status().Code
			}
			reqLogger.Error(createErr, "Job creation failed", "job", job.Name, "apiStatusCode", statusCode)
			return r.ManageError(ctx, instance, createErr)
		}
		return r.ManageSuccess(ctx, instance)
	}

	switch terminalJobCondition(existingJob) {
	case batchv1.JobComplete:
		reqLogger.Info("MustGather Job pods succeeded")
		return r.completeMustGather(ctx, reqLogger, instance, "", "MustGather Job pods succeeded")
	case batchv1.JobFailed:
		reqLogger.Info("MustGather Job pods failed")
		reason := r.buildJobFailureReason(ctx, reqLogger, existingJob)
		return r.completeMustGather(ctx, reqLogger, instance, jobFailed, reason)
	}

	instance.Status.Completed = ptr.To(false)
	return r.ManageSuccess(ctx, instance)
}

// setObservedGeneration records metadata.generation of the MustGather being
// reconciled in status.observedGeneration, allocating the status if needed.
func setObservedGeneration(instance *mustgatherv1.MustGather) {
	if instance.Status == nil {
		instance.Status = &mustgatherv1.MustGatherStatus{}
	}
	instance.Status.ObservedGeneration = ptr.To(instance.GetGeneration())
}

func terminalJobCondition(job *batchv1.Job) batchv1.JobConditionType {
	if job.Status.Active > 0 {
		return ""
	}
	hasOutcomeCondition := false
	for _, condition := range job.Status.Conditions {
		switch condition.Type {
		case batchv1.JobComplete, batchv1.JobFailed, batchv1.JobFailureTarget:
			hasOutcomeCondition = true
			if condition.Type != batchv1.JobFailureTarget && condition.Status == corev1.ConditionTrue {
				return condition.Type
			}
		}
	}
	if hasOutcomeCondition {
		return ""
	}
	if job.Status.Succeeded > 0 {
		return batchv1.JobComplete
	}
	if job.Status.Failed > ptr.Deref(job.Spec.BackoffLimit, 0) {
		return batchv1.JobFailed
	}
	return ""
}

func (r *MustGatherReconciler) cleanupCompletedMustGather(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) (reconcile.Result, error) {
	if ptr.Deref(instance.Spec.RetainResourcesOnCompletion, false) {
		return reconcile.Result{}, nil
	}
	if err := r.cleanupMustGatherResources(ctx, reqLogger, instance); err != nil {
		err = fmt.Errorf("cleanup completed MustGather: %w", err)
		if ptr.Deref(instance.Status.Status, "") == "Failed" {
			// Keep the recorded terminal failure available while cleanup retries.
			return reconcile.Result{}, err
		}
		return r.ManageError(ctx, instance, err)
	}
	return reconcile.Result{}, nil
}

func (r *MustGatherReconciler) buildJobFailureReason(ctx context.Context, reqLogger logr.Logger, job *batchv1.Job) string {
	const fallback = "MustGather Job pods failed"

	podList := &corev1.PodList{}
	if err := r.GetClient().List(ctx, podList,
		client.InNamespace(job.Namespace),
		client.MatchingLabels{"job-name": job.Name},
	); err != nil {
		reqLogger.Error(err, "failed to list pods for failure reason, using fallback")
		return fallback
	}
	if len(podList.Items) == 0 {
		return fallback
	}

	sort.Slice(podList.Items, func(i, j int) bool {
		return podList.Items[i].CreationTimestamp.After(podList.Items[j].CreationTimestamp.Time)
	})
	pod := podList.Items[0]

	var uploadCode int32
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Terminated == nil || cs.State.Terminated.ExitCode == 0 {
			continue
		}
		code := cs.State.Terminated.ExitCode
		switch cs.Name {
		case gatherContainerName:
			if cs.State.Terminated.Reason == "OOMKilled" {
				return fmt.Sprintf("gather failed (exit code %d)", code)
			}
			if code == 124 || code == 137 {
				return fmt.Sprintf("gather timed out (exit code %d)", code)
			}
			return fmt.Sprintf("gather failed (exit code %d)", code)
		case uploadContainerName:
			uploadCode = code
		}
	}
	if uploadCode != 0 {
		return fmt.Sprintf("upload failed (exit code %d)", uploadCode)
	}
	return fallback
}

// setValidationFailureStatus records a terminal preflight error. Callers must pass a
// user-safe validationErr because network-level details in SFTP connection
// failures are a reachability oracle and must not be written to status or events.
func (r *MustGatherReconciler) setValidationFailureStatus(
	ctx context.Context,
	reqLogger logr.Logger,
	instance *mustgatherv1.MustGather,
	validationType string,
	validationErr error,
) (reconcile.Result, error) {
	message := fmt.Sprintf("%s validation failed: %v", validationType, validationErr)
	return r.completeMustGather(ctx, reqLogger, instance, preflightValidationFailed, message)
}

func (r *MustGatherReconciler) completeMustGather(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather, failureReason, message string) (reconcile.Result, error) {
	setObservedGeneration(instance)
	instance.Status.Status = ptr.To("Completed")
	instance.Status.Completed = ptr.To(true)
	instance.Status.Reason = ptr.To(message)
	now := metav1.Now()
	instance.Status.LastUpdate = &now

	if failureReason != "" {
		instance.Status.Status = ptr.To("Failed")
		apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               "ReconcileError",
			Status:             metav1.ConditionTrue,
			Reason:             failureReason,
			Message:            message,
			ObservedGeneration: instance.GetGeneration(),
		})
	}

	if err := r.GetClient().Status().Update(ctx, instance); err != nil {
		return reconcile.Result{}, fmt.Errorf("persist completed MustGather status: %w", err)
	}
	if failureReason != "" {
		localmetrics.MetricMustGatherErrors.Inc()
		r.GetRecorder().Event(instance, corev1.EventTypeWarning, "ProcessingError", message)
		if failureReason == preflightValidationFailed {
			localmetrics.MetricMustGatherValidationErrors.Inc()
			return reconcile.Result{}, nil
		}
	}
	return r.cleanupCompletedMustGather(ctx, reqLogger, instance)
}

// SetupWithManager sets up the controller with the Manager.
func (r *MustGatherReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&mustgatherv1.MustGather{}, builder.WithPredicates(resourceGenerationOrFinalizerChangedPredicate())).
		Owns(&batchv1.Job{}, builder.WithPredicates(isStateUpdated())).
		Watches(
			&networkingv1.NetworkPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.mapNetworkPolicy),
			builder.WithPredicates(isNetworkPolicyChanged()),
		)

	// Watch MustGatherPolicy only when its CRD is already served. An
	// unconditional watch waits for that list during startup, and a missing
	// CRD fails startup. A CRD installed after this process starts is not
	// watched until the next restart; Job creation still reads the policy.
	discoveryClient, err := r.GetDiscoveryClient()
	if err != nil {
		return fmt.Errorf("failed to create discovery client: %w", err)
	}
	served, err := mustGatherPolicyServed(discoveryClient)
	if err != nil {
		return fmt.Errorf("failed to check whether MustGatherPolicy is served: %w", err)
	}
	if served {
		b = b.Watches(
			&mustgatherv1alpha1.MustGatherPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.mapMustGatherPolicy),
			builder.WithPredicates(isClusterMustGatherPolicy()),
		)
	} else {
		logf.Log.Info("MustGatherPolicy is not served; not watching it")
	}

	if r.TrustedCAConfigMap != "" {
		b = b.Owns(&corev1.ConfigMap{}, builder.WithPredicates(isNameEquals(r.TrustedCAConfigMap)))
	}

	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		return r.ensureAdmissionPolicy(ctx, mgr.GetClient(), mgr.GetAPIReader())
	})); err != nil {
		return fmt.Errorf("failed to add admission policy runnable: %w", err)
	}

	return b.Complete(r)
}

// groupVersionResourceLister is the discovery call used before watching MustGatherPolicy.
type groupVersionResourceLister interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// mustGatherPolicyServed reports whether operator.openshift.io/v1alpha1 lists
// mustgatherpolicies. A missing group version is not served.
func mustGatherPolicyServed(lister groupVersionResourceLister) (bool, error) {
	resources, err := lister.ServerResourcesForGroupVersion(mustgatherv1alpha1.GroupVersion.String())
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if resources == nil {
		return false, nil
	}
	for i := range resources.APIResources {
		if resources.APIResources[i].Name == mustGatherPolicyResource {
			return true, nil
		}
	}
	return false, nil
}

// mustGatherPolicyReader returns the uncached API reader. A nil reader, as in
// unit tests, falls back to the cached client.
func (r *MustGatherReconciler) mustGatherPolicyReader() client.Reader {
	if reader := r.GetAPIReader(); reader != nil {
		return reader
	}
	return r.GetClient()
}

// mapMustGatherPolicy enqueues MustGathers that have not completed. A completed
// request keeps the allowlist decision made on the reconcile that created its
// Job, and re-running it would either repeat a collection or retry a rejection
// that is already recorded. Status is the only filter: an enqueued request whose
// Job already exists takes the Job-exists path in Reconcile and does not
// re-evaluate the allowlist. The default handler would reconcile a MustGather
// named cluster.
func (r *MustGatherReconciler) mapMustGatherPolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj == nil || obj.GetName() != mustGatherPolicyName {
		return nil
	}
	list := &mustgatherv1.MustGatherList{}
	if err := r.GetClient().List(ctx, list); err != nil {
		logf.Log.Error(err, "unable to list MustGathers for MustGatherPolicy event")
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		item := &list.Items[i]
		if item.Status != nil && ptr.Deref(item.Status.Completed, false) {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(item)})
	}
	slices.SortFunc(reqs, func(a, b reconcile.Request) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return reqs
}

// addFinalizer is a function that adds a finalizer for the MustGather CR
func (r *MustGatherReconciler) addFinalizer(ctx context.Context, reqLogger logr.Logger, m *mustgatherv1.MustGather) error {
	reqLogger.Info("Adding Finalizer for the MustGather")
	m.SetFinalizers(append(m.GetFinalizers(), mustGatherFinalizer))

	// Update CR
	err := r.GetClient().Update(ctx, m)
	if err != nil {
		reqLogger.Error(err, "Failed to update MustGather with finalizer")
		return err
	}
	return nil
}

func (r *MustGatherReconciler) getJobFromInstance(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) (*batchv1.Job, error) {

	image, err := r.getMustGatherImage(ctx, instance)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errImageValidation, err)
	}

	// Inject the operator image URI from the pod's env variables
	operatorImage, varPresent := os.LookupEnv("OPERATOR_IMAGE")
	if !varPresent {
		err := goerror.New("operator image environment variable not found")
		reqLogger.Error(err, "Error: no operator image found for job template")
		return nil, err
	}

	directoryName := mustgatherutil.GenerateMustGatherDirectoryName(ctx, r.GetClient(), time.Now())

	return getJobTemplate(image, operatorImage, *instance, r.TrustedCAConfigMap, directoryName), nil
}

func (r *MustGatherReconciler) getMustGatherImage(ctx context.Context, instance *mustgatherv1.MustGather) (string, error) {
	if instance.Spec.ImageStreamRef == nil {
		// Use default image
		return r.DefaultMustGatherImage, nil
	}

	// Use custom image from ImageStream
	imageStream := &imagev1.ImageStream{}
	if err := r.GetClient().Get(ctx, types.NamespacedName{Name: instance.Spec.ImageStreamRef.Name, Namespace: r.OperatorNamespace}, imageStream); err != nil {
		return "", fmt.Errorf("failed to get imagestream %s in namespace %s: %w", instance.Spec.ImageStreamRef.Name, r.OperatorNamespace, err)
	}

	var foundTag bool
	var pullable bool
	var image string
	for _, tag := range imageStream.Status.Tags {
		if tag.Tag == instance.Spec.ImageStreamRef.Tag {
			foundTag = true
			if len(tag.Items) > 0 && tag.Items[0].DockerImageReference != "" {
				pullable = true
				image = tag.Items[0].DockerImageReference
			}
			break
		}
	}

	if !foundTag {
		return "", fmt.Errorf("imagestream tag %s not found in imagestream %s", instance.Spec.ImageStreamRef.Tag, instance.Spec.ImageStreamRef.Name)
	}

	if !pullable {
		return "", fmt.Errorf("imagestream tag %s in imagestream %s is not pullable", instance.Spec.ImageStreamRef.Tag, instance.Spec.ImageStreamRef.Name)
	}

	return image, nil
}

// cleanupMustGatherResources removes resources owned by the MustGather.
func (r *MustGatherReconciler) cleanupMustGatherResources(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) error {
	reqLogger.Info("cleaning up resources")
	// Policy cleanup must also run when the Job is already gone or foreign.
	if err := r.cleanupUploadNetworkPolicy(ctx, instance); err != nil {
		return err
	}
	if err := r.cleanupJob(ctx, reqLogger, instance); err != nil {
		return err
	}
	if r.TrustedCAConfigMap != "" {
		if err := r.cleanupTrustedCAConfigMap(ctx, reqLogger, instance); err != nil {
			return err
		}
	}
	reqLogger.V(4).Info("successfully cleaned up mustgather resources")
	return nil
}

func (r *MustGatherReconciler) cleanupJob(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) error {
	// delete job from instance namespace
	tmpJob := &batchv1.Job{}
	err := r.GetClient().Get(ctx, types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      instance.Name,
	}, tmpJob)

	if err != nil {
		if !errors.IsNotFound(err) {
			reqLogger.Info("failed to get job", "job", instance.Name)
			return err
		}
		reqLogger.Info("job not found", "job", instance.Name)
		return nil
	}

	// Only delete Jobs owned by this MustGather instance to avoid deleting unrelated Jobs.
	ownedByInstance := false
	for _, ref := range tmpJob.GetOwnerReferences() {
		if ref.UID == instance.UID {
			ownedByInstance = true
			break
		}
	}
	if !ownedByInstance {
		reqLogger.Info("job exists but is not owned by this MustGather instance, skipping cleanup",
			"job", tmpJob.Name, "jobUID", tmpJob.UID, "instanceUID", instance.UID)
		return nil
	}

	// delete pods owned by job
	podList := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(instance.Namespace),
		client.MatchingLabels{"controller-uid": string(tmpJob.UID)},
	}

	if err = r.GetClient().List(ctx, podList, listOpts...); err != nil {
		reqLogger.Error(err, "failed to list pods", "Namespace", instance.Namespace, "UID", tmpJob.UID)
		return err
	}

	podObjs := make([]client.Object, len(podList.Items))
	for i, tmpPod := range podList.Items {
		podObjs[i] = &tmpPod
	}
	err = r.DeleteResourcesIfExist(ctx, podObjs)
	if err != nil {
		reqLogger.Error(err, "failed to delete pods for job", "job", tmpJob.Name)
		return err
	}
	reqLogger.Info("deleted pods for job", "job", tmpJob.Name)

	// finally delete job
	if err := client.IgnoreNotFound(r.GetClient().Delete(ctx, tmpJob, client.Preconditions{UID: &tmpJob.UID})); err != nil {
		reqLogger.Error(err, "failed to delete job", "job", tmpJob.Name)
		return err
	}
	reqLogger.Info("deleted job", "job", tmpJob.Name)
	return nil
}

// ensureTrustedCAConfigMap copies the trustedCA ConfigMap from operator namespace to the CR namespace,
// adds/updates the ownerReference to include the MustGather CR.
func (r *MustGatherReconciler) ensureTrustedCAConfigMap(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) error {
	if instance.Namespace == r.OperatorNamespace {
		reqLogger.V(4).Info("MustGather CR is in the same namespace as the operator, skipping ConfigMap copy")
		return nil
	}

	// fetch source config map
	sourceConfigMap := &corev1.ConfigMap{}
	err := r.GetClient().Get(ctx, types.NamespacedName{
		Namespace: r.OperatorNamespace,
		Name:      r.TrustedCAConfigMap,
	}, sourceConfigMap)
	if err != nil {
		if errors.IsNotFound(err) {
			reqLogger.Info("trustedCA ConfigMap not found in operator namespace",
				"configMapName", r.TrustedCAConfigMap, "operatorNamespace", r.OperatorNamespace)
		}

		return fmt.Errorf("failed to get trustedCA ConfigMap from operator namespace: %w", err)
	}

	existingConfigMap := &corev1.ConfigMap{}
	owner := metav1.OwnerReference{
		APIVersion: mustgatherv1.GroupVersion.String(),
		Kind:       "MustGather",
		Name:       instance.Name,
		UID:        instance.UID,
	}
	err = r.GetClient().Get(ctx, types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      r.TrustedCAConfigMap,
	}, existingConfigMap)

	if err != nil {
		if !errors.IsNotFound(err) {
			return fmt.Errorf("failed to check for existing ConfigMap in instance namespace: %w", err)
		}

		// config map doesn't exist, create it with ownerReference
		newConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            r.TrustedCAConfigMap,
				Namespace:       instance.Namespace,
				Labels:          sourceConfigMap.Labels,
				OwnerReferences: []metav1.OwnerReference{owner},
			},
			Data:       sourceConfigMap.Data,
			BinaryData: sourceConfigMap.BinaryData,
		}

		err = r.GetClient().Create(ctx, newConfigMap)
		if err != nil {
			return fmt.Errorf("failed to create trustedCA ConfigMap in instance namespace: %w", err)
		}
		reqLogger.V(4).Info("successfully copied trustedCA ConfigMap",
			"configMapName", r.TrustedCAConfigMap)
		return nil
	}

	// ConfigMap exists, check if ownerReference for this instance already exists
	ownerRefExists := false
	for _, ownerRef := range existingConfigMap.OwnerReferences {
		if ownerRef.UID == instance.UID {
			ownerRefExists = true
			break
		}
	}

	// add ownerReference and update config map
	if !ownerRefExists {
		existingConfigMap.OwnerReferences = append(existingConfigMap.OwnerReferences, owner)

		err = r.GetClient().Update(ctx, existingConfigMap)
		if err != nil {
			return fmt.Errorf("failed to update ownerReferences on trustedCA ConfigMap: %w", err)
		}
		reqLogger.V(4).Info("added ownerReference to existing trustedCA ConfigMap",
			"configMapName", r.TrustedCAConfigMap)
	}

	return nil
}

// trustedCAForJob prepares the effective ConfigMap mounted by the Job.
// A nil bundle selects system roots when ready. An empty configured bundle is non-nil.
func (r *MustGatherReconciler) trustedCAForJob(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) ([]byte, bool, error) {
	if r.TrustedCAConfigMap == "" {
		return nil, true, nil
	}
	if err := r.ensureTrustedCAConfigMap(ctx, reqLogger, instance); err != nil {
		if errors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	cm := &corev1.ConfigMap{}
	if err := r.GetClient().Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: r.TrustedCAConfigMap}, cm); err != nil {
		if errors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	bundle, hasBinaryBundle := cm.BinaryData[trustedCABundleKey]
	pem, hasTextBundle := cm.Data[trustedCABundleKey]
	if hasTextBundle {
		bundle = []byte(pem)
	}
	if len(bundle) == 0 && cm.Labels[trustedCAInjectionLabel] == "true" {
		return nil, false, nil
	}
	if !hasBinaryBundle && !hasTextBundle {
		reqLogger.Info("Configured trusted CA ConfigMap is missing the bundle key. Set the key in this namespace to the verified PEM bundle.",
			"configMapNamespace", cm.Namespace, "configMapName", cm.Name, "key", trustedCABundleKey)
	}
	if bundle == nil {
		bundle = []byte{}
	}
	return bundle, true, nil
}

// cleanupTrustedCAConfigMap removes the owner reference for the given instance from the trustedCA ConfigMap.
// If there are other owner references, UPDATE the ConfigMap to remove only this instance's owner reference.
// If the instance is the only owner, the ConfigMap is DELETEd.
func (r *MustGatherReconciler) cleanupTrustedCAConfigMap(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) error {
	if instance.Namespace == r.OperatorNamespace {
		return nil
	}

	existingConfigMap := &corev1.ConfigMap{}
	err := r.GetClient().Get(ctx, types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      r.TrustedCAConfigMap,
	}, existingConfigMap)

	if err != nil {

		// continue cleanup: in absence of the ConfigMap
		if errors.IsNotFound(err) {
			reqLogger.V(4).Info("trustedCA ConfigMap not found, nothing to cleanup",
				"configMapName", r.TrustedCAConfigMap)
			return nil
		}
		return fmt.Errorf("failed to get trustedCA ConfigMap: %w", err)
	}

	updatedOwnerRefs := make([]metav1.OwnerReference, 0, len(existingConfigMap.OwnerReferences))
	for _, ownerRef := range existingConfigMap.OwnerReferences {
		if ownerRef.UID != instance.UID {
			updatedOwnerRefs = append(updatedOwnerRefs, ownerRef)
		}
	}
	if len(updatedOwnerRefs) == len(existingConfigMap.OwnerReferences) {
		return nil
	}

	// If no owner references remain, delete the ConfigMap
	if len(updatedOwnerRefs) == 0 {
		preconditions := client.Preconditions{UID: &existingConfigMap.UID, ResourceVersion: &existingConfigMap.ResourceVersion}
		if err := client.IgnoreNotFound(r.GetClient().Delete(ctx, existingConfigMap, preconditions)); err != nil {
			return fmt.Errorf("failed to delete trustedCA ConfigMap: %w", err)
		}

		reqLogger.V(4).Info("deleted trustedCA ConfigMap",
			"configMapName", r.TrustedCAConfigMap)
		return nil
	}

	// Else, update the ConfigMap to remove only this instance's owner reference
	updatedConfigMap := existingConfigMap.DeepCopy()
	updatedConfigMap.OwnerReferences = updatedOwnerRefs
	err = r.GetClient().Update(ctx, updatedConfigMap)
	if err != nil {
		return fmt.Errorf("failed to update trustedCA ConfigMap owner references: %w", err)
	}
	reqLogger.V(4).Info("removed ownerReference from trustedCA ConfigMap",
		"configMapName", r.TrustedCAConfigMap, "remainingNumOwners", len(updatedOwnerRefs))
	return nil
}
