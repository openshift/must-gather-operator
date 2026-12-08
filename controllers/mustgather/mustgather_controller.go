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

const mustGatherFinalizer = "finalizer.mustgathers.operator.openshift.io"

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

	// Fetch the MustGather instance
	instance := &mustgatherv1.MustGather{}
	err := r.GetClient().Get(ctx, request.NamespacedName, instance)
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

	// Record the generation this reconcile observed.
	setObservedGeneration(instance)

	// Completed requests may need another cleanup attempt, but must never run
	// another collection when an owned resource event arrives after Job deletion.
	//
	// Example timeline (retainResourcesOnCompletion=false):
	//  1) Job Succeeded → status.completed=true, status update persisted.
	//  2) cleanupMustGatherResources deletes the Job (and upload NP).
	//  3) Job delete enqueues the MustGather again via Owns(Job).
	//  4) This branch runs cleanup again if anything remains, then returns
	//     without recreating the Job or re-applying gather policies.
	// With retain=true, step 2/4 skip explicit cleanup; owner GC still applies
	// when the CR itself is deleted.
	if instance.Status != nil && ptr.Deref(instance.Status.Completed, false) {
		if !ptr.Deref(instance.Spec.RetainResourcesOnCompletion, false) {
			if err := r.cleanupMustGatherResources(ctx, reqLogger, instance); err != nil {
				return r.ManageError(ctx, instance, err)
			}
		}
		return reconcile.Result{}, nil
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

	// perform CA config map copy, iff set in caller
	if r.TrustedCAConfigMap != "" {
		if err := r.ensureTrustedCAConfigMap(ctx, reqLogger, instance); err != nil {
			if hasSFTPUpload(*instance) {
				if errors.IsNotFound(err) {
					return reconcile.Result{RequeueAfter: sftpDependencyRetryDelay}, nil
				}
				return reconcile.Result{}, err
			}
			reqLogger.Error(err, "failed to ensure trustedCA ConfigMap exists")
			return r.ManageError(ctx, instance, err)
		}
	}

	if cmName := getObfuscateConfigMapRefName(instance.Spec.Obfuscate); cmName != "" {
		cm := &corev1.ConfigMap{}
		if err := r.GetClient().Get(ctx, types.NamespacedName{
			Name: cmName, Namespace: instance.Namespace,
		}, cm); err != nil {
			reqLogger.Error(err, "obfuscation ConfigMap not found", "configMapName", cmName, "namespace", instance.Namespace)
			return r.ManageError(ctx, instance, fmt.Errorf("obfuscation ConfigMap %q not found in namespace %q: %w", cmName, instance.Namespace, err))
		}
	}

	// Network policies are reconciled on every pass, not only before the Job is
	// created, so that a policy deleted or edited while the gather pods run is
	// repaired rather than left missing for the rest of the collection.
	if err := r.reconcileNetworkPolicies(ctx, instance); err != nil {
		if goerror.Is(err, errSFTPPolicyInput) {
			return r.setValidationFailureStatus(ctx, reqLogger, instance, ProtocolSFTP, err)
		}
		return r.ManageError(ctx, instance, err)
	}

	existingJob := &batchv1.Job{}
	err = r.GetClient().Get(ctx, types.NamespacedName{
		Name:      instance.Name,
		Namespace: instance.Namespace,
	}, existingJob)

	if err != nil {
		if !errors.IsNotFound(err) {
			reqLogger.Error(err, "unable to look up", "job", types.NamespacedName{
				Name:      instance.Name,
				Namespace: instance.Namespace,
			})
			return r.ManageError(ctx, instance, err)
		}

		// Job not found — build the template and validate before creating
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
			if instance.Status == nil {
				instance.Status = &mustgatherv1.MustGatherStatus{}
			}
			instance.Status.InheritsPolicy = inheritedPolicyFrom(policy)
			effectiveHost := effectiveSFTPHost(instance.Spec.UploadTarget.SFTP)
			if allowlistErr := validateSFTPHostAllowlist(policy, effectiveHost); allowlistErr != nil {
				reqLogger.Error(allowlistErr, "SFTP host allowlist validation failed", "host", effectiveHost)
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ValidationSFTPHostAllowlist, allowlistErr)
			}

			bundle, ready, err := r.sftpCAForPreflight(ctx, reqLogger, instance.Namespace)
			if err != nil {
				return reconcile.Result{}, err
			}
			if !ready {
				reqLogger.V(4).Info("Waiting for configured SFTP trusted CA bundle")
				return reconcile.Result{RequeueAfter: sftpDependencyRetryDelay}, nil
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
				return r.setValidationFailureStatus(ctx, reqLogger, instance, ProtocolSFTP, goerror.New(sftpValidationFailedUserMessage))
			}

			reqLogger.Info("SFTP credentials validated successfully")
		}

		if err := controllerutil.SetControllerReference(instance, job, r.GetScheme()); err != nil {
			return r.ManageError(ctx, instance, fmt.Errorf("set must-gather Job owner: %w", err))
		}
		if err := r.GetClient().Create(ctx, job); err != nil && !errors.IsAlreadyExists(err) {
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
		// Increment prometheus metrics for must gather total
		localmetrics.MetricMustGatherTotal.Inc()
		return r.ManageSuccess(ctx, instance)
	}

	// Check status of job and update any metric counts
	if existingJob.Status.Active > 0 {
		reqLogger.Info("mustgather Job pods are still running")
	} else {
		// if the job has been marked as Succeeded or Failed but instance has no DeletionTimestamp,
		// requeue instance to handle resource clean-up (delete secret, job, and MustGather)
		if existingJob.Status.Succeeded > 0 {
			reqLogger.Info("mustgather Job pods succeeded")
			return r.handleJobCompletion(ctx, reqLogger, instance, "Completed", "MustGather Job pods succeeded")
		}
		backoffLimit := int32(0)
		if existingJob.Spec.BackoffLimit != nil {
			backoffLimit = *existingJob.Spec.BackoffLimit
		}
		if existingJob.Status.Failed > backoffLimit {
			reqLogger.Info("MustGather Job pods failed")
			localmetrics.MetricMustGatherErrors.Inc()
			reason := r.buildJobFailureReason(ctx, reqLogger, existingJob)
			return r.handleJobCompletion(ctx, reqLogger, instance, "Failed", reason)
		}
	}

	// if we get here it means that either
	// 1. the mustgather instance was updated, which we don't support and we are going to ignore
	// 2. the job was updated, probably the status piece. we should the update the status of the instance, not supported yet.

	return r.updateStatus(ctx, instance, existingJob)

}

// setObservedGeneration records metadata.generation of the MustGather being
// reconciled in status.observedGeneration, allocating the status if needed.
func setObservedGeneration(instance *mustgatherv1.MustGather) {
	if instance.Status == nil {
		instance.Status = &mustgatherv1.MustGatherStatus{}
	}
	instance.Status.ObservedGeneration = ptr.To(instance.GetGeneration())
}

func (r *MustGatherReconciler) handleJobCompletion(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather, status string, reason string) (reconcile.Result, error) {
	setObservedGeneration(instance)
	instance.Status.Status = ptr.To(status)
	instance.Status.Completed = ptr.To(true)
	instance.Status.Reason = ptr.To(reason)
	err := r.GetClient().Status().Update(ctx, instance)
	if err != nil {
		reqLogger.Error(err, "unable to update instance", "instance", instance.Name)
		return r.ManageError(ctx, instance, err)
	}

	if instance.Spec.RetainResourcesOnCompletion == nil || !*instance.Spec.RetainResourcesOnCompletion {
		err := r.cleanupMustGatherResources(ctx, reqLogger, instance)
		if err != nil {
			reqLogger.Error(err, "failed to cleanup MustGather resources")
			return r.ManageError(ctx, instance, err)
		}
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

func (r *MustGatherReconciler) updateStatus(ctx context.Context, instance *mustgatherv1.MustGather, job *batchv1.Job) (reconcile.Result, error) {
	setObservedGeneration(instance)
	instance.Status.Completed = ptr.To(!job.Status.CompletionTime.IsZero())

	return r.ManageSuccess(ctx, instance)
}

// setValidationFailureStatus updates the MustGather status to indicate a validation failure.
// It sets the status to Failed, marks it as completed, updates the reason with the validation type, and sets the timestamp.
// validationType should describe what kind of validation failed (e.g., "SFTP", "Service Account", "Secret").
// Callers must pass a user-safe validationErr: network-level details in SFTP connection
// failures are a reachability oracle and must not be written to status or events.
func (r *MustGatherReconciler) setValidationFailureStatus(
	ctx context.Context,
	reqLogger logr.Logger,
	instance *mustgatherv1.MustGather,
	validationType string,
	validationErr error,
) (reconcile.Result, error) {
	errorMessage := fmt.Sprintf("%s validation failed: %v", validationType, validationErr)

	setObservedGeneration(instance)
	instance.Status.Status = ptr.To("Failed")
	instance.Status.Completed = ptr.To(true)
	instance.Status.Reason = ptr.To(errorMessage)
	now := metav1.Now()
	instance.Status.LastUpdate = &now

	apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               "ReconcileError",
		Status:             metav1.ConditionTrue,
		Reason:             "ValidationFailed",
		Message:            errorMessage,
		ObservedGeneration: instance.GetGeneration(),
	})

	// Record a warning event for the validation failure
	r.GetRecorder().Event(instance, "Warning", "ProcessingError", errorMessage)

	if statusErr := r.GetClient().Status().Update(ctx, instance); statusErr != nil {
		reqLogger.Error(statusErr, "failed to update status after validation error")
		return r.ManageError(ctx, instance, statusErr)
	}
	return reconcile.Result{}, nil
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

// cleanupMustGatherResources cleans up the secret, job, and pods associated with a MustGather instance
func (r *MustGatherReconciler) cleanupMustGatherResources(ctx context.Context, reqLogger logr.Logger, instance *mustgatherv1.MustGather) error {
	reqLogger.Info("cleaning up resources")
	// Policy cleanup must also run when the Job is already gone or foreign.
	if err := r.cleanupUploadNetworkPolicy(ctx, instance); err != nil {
		return err
	}
	var err error

	// delete job from instance namespace
	tmpJob := &batchv1.Job{}
	err = r.GetClient().Get(ctx, types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      instance.Name,
	}, tmpJob)

	if err != nil {
		if !errors.IsNotFound(err) {
			reqLogger.Info("failed to get job", "job", instance.Name)
			return err
		}
		reqLogger.Info("job not found", "job", instance.Name)
		reqLogger.V(4).Info("successfully cleaned up mustgather resources")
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
	err = r.GetClient().Delete(ctx, tmpJob)
	if err != nil {
		reqLogger.Error(err, "failed to delete job", "job", tmpJob.Name)
		return err
	}
	reqLogger.Info("deleted job", "job", tmpJob.Name)

	if r.TrustedCAConfigMap != "" {
		if err := r.cleanupTrustedCAConfigMap(ctx, reqLogger, instance); err != nil {
			reqLogger.Error(err, "failed to cleanup trustedCA ConfigMap")
			return err
		}
	}

	reqLogger.V(4).Info("successfully cleaned up mustgather resources")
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
				Name:      r.TrustedCAConfigMap,
				Namespace: instance.Namespace,
				Labels:    sourceConfigMap.Labels,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: instance.APIVersion,
						Kind:       instance.Kind,
						Name:       instance.Name,
						UID:        instance.UID,
					},
				},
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
		existingConfigMap.OwnerReferences = append(existingConfigMap.OwnerReferences, metav1.OwnerReference{
			APIVersion: instance.APIVersion,
			Kind:       instance.Kind,
			Name:       instance.Name,
			UID:        instance.UID,
		})

		err = r.GetClient().Update(ctx, existingConfigMap)
		if err != nil {
			return fmt.Errorf("failed to update ownerReferences on trustedCA ConfigMap: %w", err)
		}
		reqLogger.V(4).Info("added ownerReference to existing trustedCA ConfigMap",
			"configMapName", r.TrustedCAConfigMap)
	}

	return nil
}

// sftpCAForPreflight reads the effective ConfigMap that the upload Pod mounts.
// A nil bundle selects system roots. A configured static empty bundle reaches
// the transport as a non-nil slice and fails its trust check before dialing.
func (r *MustGatherReconciler) sftpCAForPreflight(ctx context.Context, reqLogger logr.Logger, namespace string) ([]byte, bool, error) {
	if r.TrustedCAConfigMap == "" {
		return nil, true, nil
	}
	cm := &corev1.ConfigMap{}
	if err := r.GetClient().Get(ctx, types.NamespacedName{Namespace: namespace, Name: r.TrustedCAConfigMap}, cm); err != nil {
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
		reqLogger.Info("Configured SFTP trusted CA ConfigMap is missing the bundle key. Set the key in this namespace to the verified PEM bundle.",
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

	// If no owner references remain, delete the ConfigMap
	if len(updatedOwnerRefs) == 0 {
		err = r.GetClient().Delete(ctx, existingConfigMap)
		if err != nil {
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
