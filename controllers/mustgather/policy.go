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
	"slices"
	"strings"

	mustgatherv1 "github.com/openshift/must-gather-operator/api/v1"
	mustgatherv1alpha1 "github.com/openshift/must-gather-operator/api/v1alpha1" //nolint:depguard // MustGatherPolicy is served only as v1alpha1.
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// mustGatherPolicyName is the only permitted metadata.name of the
	// cluster-scoped MustGatherPolicy singleton.
	mustGatherPolicyName = "cluster"

	// mustGatherPolicyResource is the plural name of the MustGatherPolicy CRD.
	mustGatherPolicyResource = "mustgatherpolicies"

	// defaultSFTPHost is the apiserver default for SFTPSpec.Host.
	// Kubebuilder default markers cannot reference this constant, so the
	// marker literals in v1 and v1alpha1 must stay equal to this string.
	defaultSFTPHost = "sftp.access.redhat.com"

	sftpHostNotPermittedMessage = "SFTP host is not permitted by MustGatherPolicy"

	mustGatherPolicyKind = "MustGatherPolicy"
)

// addMustGatherPolicyToScheme registers the v1alpha1 MustGatherPolicy kind.
// The reconciler reads that kind, which is not part of the v1 scheme.
func addMustGatherPolicyToScheme(s *runtime.Scheme) error {
	return mustgatherv1alpha1.AddToScheme(s)
}

// getMustGatherPolicy reads the MustGatherPolicy singleton from the API
// server rather than the cache, so a CRD that is not served returns NoMatch
// instead of starting an informer and waiting for its first list.
//
// A missing object and an unserved kind both return a nil policy: creating a
// policy is opt-in, and until one exists MustGather behaviour is unchanged.
// Any other error is returned so the caller can requeue.
func (r *MustGatherReconciler) getMustGatherPolicy(ctx context.Context) (*mustgatherv1alpha1.MustGatherPolicy, error) {
	policy := &mustgatherv1alpha1.MustGatherPolicy{}
	err := r.mustGatherPolicyReader().Get(ctx, types.NamespacedName{Name: mustGatherPolicyName}, policy)
	if err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return policy, nil
}

// inheritedPolicyFrom copies the MustGatherPolicy identity observed for this
// reconcile. Callers pass that same object into the status update and do not
// read the policy again. A nil policy leaves inheritsPolicy unset. namespace
// and fieldPath stay empty.
func inheritedPolicyFrom(policy *mustgatherv1alpha1.MustGatherPolicy) *mustgatherv1.InheritedPolicy {
	if policy == nil {
		return nil
	}
	generation := policy.GetGeneration()
	return &mustgatherv1.InheritedPolicy{
		ObjectReference: corev1.ObjectReference{
			APIVersion:      mustgatherv1alpha1.GroupVersion.String(),
			Kind:            mustGatherPolicyKind,
			Name:            policy.GetName(),
			UID:             policy.GetUID(),
			ResourceVersion: policy.GetResourceVersion(),
		},
		ObservedGeneration: &generation,
	}
}

// effectiveSFTPHost returns the SFTP hostname that will be used for upload,
// applying the CRD default when the MustGather leaves host unset or blank.
func effectiveSFTPHost(sftp *mustgatherv1.SFTPSpec) string {
	if sftp == nil {
		return defaultSFTPHost
	}
	host := strings.TrimSpace(derefString(sftp.Host))
	if host == "" {
		return defaultSFTPHost
	}
	return host
}

// validateSFTPHostAllowlist checks the MustGather SFTP host against
// MustGatherPolicy.spec.uploadTargets.
//
// Semantics:
//   - policy == nil: no constraint. Creating a policy is opt-in.
//   - policy present with spec or uploadTargets omitted: no upload is permitted.
//   - uploadTargets set, SFTP not in allowedTypes: reject.
//   - SFTP allowed, sftp omitted or allowedHosts empty: reject.
//   - allowedHosts non-empty: effective host must match exactly.
func validateSFTPHostAllowlist(policy *mustgatherv1alpha1.MustGatherPolicy, host string) error {
	if policy == nil {
		return nil
	}
	if policy.Spec == nil || policy.Spec.UploadTargets == nil {
		return fmt.Errorf("%s: no upload destination is permitted", sftpHostNotPermittedMessage)
	}

	uploadTargets := policy.Spec.UploadTargets
	if !slices.Contains(uploadTargets.AllowedTypes, mustgatherv1alpha1.UploadTypeSFTP) {
		return fmt.Errorf("%s: SFTP is not listed in allowedTypes", sftpHostNotPermittedMessage)
	}

	if uploadTargets.SFTP == nil || len(uploadTargets.SFTP.AllowedHosts) == 0 {
		return fmt.Errorf("%s: no SFTP hosts are permitted by policy", sftpHostNotPermittedMessage)
	}

	if !slices.Contains(uploadTargets.SFTP.AllowedHosts, host) {
		return fmt.Errorf("%s: %q is not in allowedHosts", sftpHostNotPermittedMessage, host)
	}

	return nil
}
