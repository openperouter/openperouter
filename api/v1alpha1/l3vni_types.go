/*
Copyright 2024.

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

// L3VNISpec defines the desired state of VNI.
// +kubebuilder:validation:XValidation:rule="!has(self.hostSession) || !has(self.hostSession.hostASN) || self.hostSession.hostASN != self.hostSession.asn",message="hostASN must be different from asn"
type L3VNISpec struct {
	// nodeSelector specifies which nodes this L3VNI applies to.
	// If empty or not specified, applies to all nodes.
	// Multiple L3VNIs can match the same node.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// vrf is the name of the linux VRF to be used inside the PERouter namespace.
	// Immutable once set, to change it recreate the object using different value.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z][a-zA-Z0-9_-]*$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="vrf is immutable; delete and recreate the object to change it"
	// +required
	VRF string `json:"vrf,omitempty"`

	// vni is the VXLan VNI to be used
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16777215
	// +required
	VNI int32 `json:"vni,omitempty"`

	// rdAssignedNumber sets the Route Distinguisher's Assigned Number subfield.
	// The Administrator subfield is the originating node's router ID, forming
	// a Type 1 Route Distinguisher as defined in RFC4364.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	RDAssignedNumber *int32 `json:"rdAssignedNumber,omitempty"`

	// vxlanPort is the port to be used for VXLan encapsulation.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +default=4789
	// +optional
	VXLanPort *int32 `json:"vxlanPort,omitempty"`

	// underlayAddressFamily selects which VTEP address family to use for this VNI's
	// VXLAN interface. When omitted, defaults to the available family in the underlay
	// (IPv4 preferred in dual-stack).
	// +kubebuilder:validation:Enum=IPv4;IPv6
	// +optional
	UnderlayAddressFamily *string `json:"underlayAddressFamily,omitempty"`

	// hostSession is the configuration for the host session.
	// +optional
	HostSession *HostSession `json:"hostSession,omitempty"`

	// exportRTs are the Route Targets to be used for exporting routes.
	// RouteTarget defines a BGP Extended Community for route filtering.
	// +optional
	// +kubebuilder:validation:MaxItems:=100
	// +listType=atomic
	ExportRTs []RouteTarget `json:"exportRTs,omitempty"`

	// importRTs are the Route Targets to be used for importing routes.
	// RouteTarget defines a BGP Extended Community for route filtering.
	// +optional
	// +kubebuilder:validation:MaxItems:=100
	// +listType=atomic
	ImportRTs []RouteTarget `json:"importRTs,omitempty"`
}

// RouteTarget defines a BGP Extended Community for route filtering.
//
// Supports two formats per RFC 4360:
//   - ASN:NN   (e.g. "64514:100")        where ASN is a 2- or 4-byte ASN (<= 4294967295)
//   - IP:NN    (e.g. "192.168.1.1:100")  where IP is a valid IPv4 address
//
// +kubebuilder:validation:MaxLength:=21
type RouteTarget string

// L3VNIStatus defines the observed state of L3VNI.
type L3VNIStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:webhook:verbs=create;update,path=/validate-openperouter-io-v1alpha1-l3vni,mutating=false,failurePolicy=fail,groups=network.openperouter.io,resources=l3vnis,versions=v1alpha1,name=l3vnivalidationwebhook.openperouter.io,sideEffects=None,admissionReviewVersions=v1
// +kubebuilder:printcolumn:name="VNI",type=integer,JSONPath=`.spec.vni`
// +kubebuilder:printcolumn:name="VRF",type=string,JSONPath=`.spec.vrf`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// L3VNI represents a VXLan L3VNI to receive EVPN type 5 routes
// from.
type L3VNI struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of L3VNI.
	// +required
	Spec L3VNISpec `json:"spec,omitzero"`
	// status defines the observed state of L3VNI.
	// +optional
	Status *L3VNIStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// L3VNIList contains a list of L3VNI.
type L3VNIList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []L3VNI `json:"items"`
}
