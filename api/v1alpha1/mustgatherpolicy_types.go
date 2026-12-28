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
	networkingv1 "k8s.io/api/networking/v1"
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

	// networkPolicy adds traffic allowances for gather pods in each namespace
	// where a Job starts. Existing baseline and upload allowances still apply.
	// +optional
	NetworkPolicy *NetworkPolicyProfile `json:"networkPolicy,omitempty"`
}

// NetworkPolicyProfile configures the shared must-gather-custom NetworkPolicy.
type NetworkPolicyProfile struct {
	// spec defines traffic rules. The operator selects the gather pods.
	// +required
	Spec *NetworkPolicyRules `json:"spec,omitempty"`
}

// NetworkPolicyRules exposes traffic rules without the top-level pod selector.
// +kubebuilder:validation:XValidation:rule="has(self.ingress) && size(self.ingress) > 0 || has(self.egress) && size(self.egress) > 0",message="provide at least one ingress or egress rule"
// +kubebuilder:validation:XValidation:rule="!has(self.policyTypes) || !has(self.ingress) || size(self.ingress) == 0 || 'Ingress' in self.policyTypes",message="ingress rules require Ingress in policyTypes when specified"
// +kubebuilder:validation:XValidation:rule="!has(self.policyTypes) || !has(self.egress) || size(self.egress) == 0 || 'Egress' in self.policyTypes",message="egress rules require Egress in policyTypes when specified"
type NetworkPolicyRules struct {
	// policyTypes lists the traffic directions. If omitted, directions are inferred from the rules.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=Ingress;Egress
	PolicyTypes []networkingv1.PolicyType `json:"policyTypes,omitempty"`

	// ingress lists additional inbound allowances for gather pods.
	// +optional
	// +listType=atomic
	Ingress []networkingv1.NetworkPolicyIngressRule `json:"ingress,omitempty"`

	// egress lists additional outbound allowances for gather pods.
	// +optional
	// +listType=atomic
	Egress []networkingv1.NetworkPolicyEgressRule `json:"egress,omitempty"`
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

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:storageversion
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
