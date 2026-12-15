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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MustGatherPolicySpec defines the cluster-wide upload allow list for
// must-gather runs. Storage, resource, and NetworkPolicy fields from the
// enhancement are intentionally absent until a controller enforces them.
type MustGatherPolicySpec struct {
	// uploadTargets is an allow list constraining where collected data may be
	// uploaded. When omitted or empty, no upload target is permitted.
	// +optional
	UploadTargets *UploadTargetPolicy `json:"uploadTargets,omitempty"`
}

// UploadTargetPolicy constrains the upload destinations a MustGather may use.
//
// allowedTypes is the discriminator: it says which upload target types are
// permitted at all. Constraints specific to a type live in the sub-field named
// for that type (sftp today), so a new type is added by appending one enum value
// and one sub-field, without reinterpreting any existing field.
//
// +kubebuilder:validation:XValidation:rule="!has(self.sftp) || (has(self.allowedTypes) && 'SFTP' in self.allowedTypes)",message="sftp may only be set when SFTP is listed in allowedTypes"
type UploadTargetPolicy struct {
	// allowedTypes lists the upload target types permitted by this policy. When
	// omitted or empty, no upload target is permitted.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=SFTP
	AllowedTypes []UploadType `json:"allowedTypes,omitempty"`

	// sftp constrains SFTP upload targets. It may only be set when SFTP appears
	// in allowedTypes. When SFTP is allowed and this is omitted, no SFTP host is
	// permitted.
	// +optional
	SFTP *SFTPUploadTargetPolicy `json:"sftp,omitempty"`
}

// SFTPUploadTargetPolicy constrains SFTP upload destinations.
type SFTPUploadTargetPolicy struct {
	// allowedHosts is an allow list of SFTP destination hostnames permitted as
	// upload targets. When omitted or empty, no SFTP host is permitted.
	// +optional
	// +listType=set
	AllowedHosts []string `json:"allowedHosts,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:storageversion
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="MustGatherPolicy is a singleton; metadata.name must be 'cluster'"

// MustGatherPolicy is the cluster-scoped upload allow list for must-gather runs.
//
// Phase 1 serves this kind only on operator.openshift.io/v1alpha1. It is a
// singleton: metadata.name must be "cluster". This version has no status:
// nothing reconciles the policy object yet. The schema may change before the
// API is promoted to v1.
type MustGatherPolicy struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the upload-target allow list for must-gather runs.
	// +optional
	Spec *MustGatherPolicySpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// MustGatherPolicyList contains a list of MustGatherPolicy.
type MustGatherPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard list metadata.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items contains the MustGatherPolicy resources.
	Items []MustGatherPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MustGatherPolicy{}, &MustGatherPolicyList{})
}
