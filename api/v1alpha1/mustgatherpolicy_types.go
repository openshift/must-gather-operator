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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MustGatherPolicySpec defines configurations that are enforced
// onto every MustGather run on the cluster.
type MustGatherPolicySpec struct {
	// uploadTargets restricts where the data collected by a MustGather run may be
	// uploaded to. A MustGather may only upload to a destination that this allowlist permits.
	// When omitted, no upload destination is permitted and collected data
	// cannot be uploaded off the cluster.
	// +optional
	UploadTargets *UploadTargetPolicy `json:"uploadTargets,omitempty"`

	// storage is the cluster default storage used to persist the data collected
	// by a MustGather run. When set, the operator provisions and manages a
	// PersistentVolumeClaim for every MustGather that does not define its own
	// spec.storage, so users no longer have to create a claim by hand.
	// When omitted, a MustGather without spec.storage collects into an
	// ephemeral volume and the collected data is not persisted on the cluster.
	// +optional
	Storage *PolicyStorage `json:"storage,omitempty"`
}

// PolicyStorage is the cluster default storage for MustGather runs.
type PolicyStorage struct {
	// type is the kind of storage to provision. The only supported value is
	// PersistentVolume.
	// +required
	Type StorageType `json:"type,omitempty"`

	// persistentVolume describes the PersistentVolumeClaims the operator
	// provisions for MustGather runs and how long they are kept.
	// +required
	PersistentVolume ManagedPersistentVolumeConfig `json:"persistentVolume,omitzero"`
}

// ManagedPersistentVolumeConfig describes the PersistentVolumeClaims that the
// operator provisions on behalf of MustGather runs.
//
// +kubebuilder:validation:XValidation:rule="quantity(self.size).compareTo(quantity(oldSelf.size)) >= 0",message="size cannot be decreased; volume shrinking is not supported"
type ManagedPersistentVolumeConfig struct {
	// storageClassName is the StorageClass the claims are provisioned from, for
	// example "thin-csi". When omitted, the cluster default StorageClass is used.
	// Increasing size only takes effect on existing volumes when this
	// StorageClass sets allowVolumeExpansion to true.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="!format.dns1123Subdomain().validate(self).hasValue()",message="a lowercase RFC 1123 subdomain must consist of lower case alphanumeric characters, '-' or '.', and must start and end with an alphanumeric character."
	StorageClassName *string `json:"storageClassName,omitempty"`

	// size is the capacity requested for each claim, for example "50Gi".
	// A MustGather run that collects more data than this fails; it is not
	// given a larger volume while it runs.
	// This value may be increased later to request expansion of the volumes
	// the operator already manages, and it may never be decreased.
	// +required
	// +kubebuilder:validation:XValidation:rule="quantity(self).isGreaterThan(quantity('0'))",message="size must be greater than 0"
	Size resource.Quantity `json:"size,omitzero"`

	//nolint:kubeapilinter //reason: duration string matches MustGather.spec.mustGatherTimeout, which is already served as a duration
	// retentionPeriod is how long a provisioned volume and the data on it are
	// kept after the MustGather run that used it finishes, written as a duration
	// such as "168h" for seven days. The operator deletes the volume once that
	// time has passed, including when the MustGather itself was deleted earlier.
	// When omitted, provisioned volumes are kept until an administrator deletes
	// them.
	// +optional
	// +kubebuilder:validation:Format=duration
	RetentionPeriod *metav1.Duration `json:"retentionPeriod,omitempty"`
}

// UploadTargetPolicy is the allow list of upload destinations that MustGather
// runs may use. An upload is permitted only when both the upload method is
// listed in allowedTypes and the destination it uses is listed in the settings for that method.
// Only SFTP uploads are currently supported through sftp.allowedHosts.
//
// +kubebuilder:validation:XValidation:rule="!has(self.sftp) || (has(self.allowedTypes) && 'SFTP' in self.allowedTypes)",message="sftp may only be set when SFTP is listed in allowedTypes"
type UploadTargetPolicy struct {
	// allowedTypes is the list of upload methods that MustGather runs are permitted
	// to use. The only supported value is SFTP.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=SFTP
	AllowedTypes []UploadType `json:"allowedTypes,omitempty"`

	// sftp contains SFTP related enforcement settings.
	// It may only be set when SFTP appears in allowedTypes.
	// +optional
	SFTP *SFTPUploadTargetPolicy `json:"sftp,omitempty"`
}

// SFTPUploadTargetPolicy constrains SFTP upload destinations.
type SFTPUploadTargetPolicy struct {
	// allowedHosts is the list of SFTP server hosts that MustGather runs are
	// permitted to upload to, for example "sftp.access.redhat.com". A value must
	// match the host of the upload target exactly; wildcards are not supported.
	// Each entry must be an IPv4 address, an IPv6 address, or a lowercase RFC 1123 hostname.
	// To allow uploads to the Red Hat case management endpoint, include
	// "sftp.access.redhat.com" to this list.
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:XValidation:rule="isIP(self) || (!self.matches('^[0-9.]+$') && !format.dns1123Subdomain().validate(self).hasValue())",message="must be a valid IPv4 address, IPv6 address, or RFC 1123 hostname"
	AllowedHosts []string `json:"allowedHosts,omitempty"`
}

// MustGatherPolicyStatus reports what the operator has applied for this policy.
type MustGatherPolicyStatus struct {
	// conditions report the latest observations of the policy rollout.
	// Known condition types are:
	//   "Available"         the policy is valid and in effect for new MustGather runs.
	//   "Progressing"       the volumes the operator manages are being updated to match the policy.
	//   "Degraded"          one or more managed volumes could not be updated; the message names them.
	//   "RequiresResizing"  a requested size increase has not reached every managed volume yet.
	//   "ResizingCompleted" the requested size increase has been applied to every managed volume.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// observedGeneration is the metadata.generation of this policy that the
	// operator has most recently applied.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`

	// observedStorageSizeOnSync is the volume capacity the operator most
	// recently applied to the claims it manages. While a requested size
	// increase is still being applied, or has failed, it is smaller than
	// spec.storage.persistentVolume.size.
	// +optional
	ObservedStorageSizeOnSync *resource.Quantity `json:"observedStorageSizeOnSync,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="MustGatherPolicy is a singleton; metadata.name must be 'cluster'"

// MustGatherPolicy sets cluster-wide configurations on MustGather runs.
// It is a singleton and the object must be named "cluster".
//
// A cluster has no MustGatherPolicy by default. Creating a new one is how an
// administrator opts in to enforce configuration for all new MustGather runs.
type MustGatherPolicy struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the configurations that apply to MustGather runs.
	// +required
	Spec *MustGatherPolicySpec `json:"spec,omitempty"`

	// status is the observed state of the policy.
	// +optional
	Status *MustGatherPolicyStatus `json:"status,omitempty"`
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
