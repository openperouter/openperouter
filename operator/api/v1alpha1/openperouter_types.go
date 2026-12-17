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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// OpenPERouterName is the name of the configuration resource reconciled by the operator.
const OpenPERouterName = "openperouter"

type LogLevel string

// These are valid logging level for OpenPERouter components.
const (
	LogLevelAll   LogLevel = "all"
	LogLevelDebug LogLevel = "debug"
	LogLevelInfo  LogLevel = "info"
	LogLevelWarn  LogLevel = "warn"
	LogLevelError LogLevel = "error"
	LogLevelNone  LogLevel = "none"
)

// OpenPERouterSpec defines the desired state of OpenPERouter
type OpenPERouterSpec struct {
	// logLevel defines the verbosity of the controller and the router logging.
	// Allowed values are: all, debug, info, warn, error, none. (default: info)
	// +optional
	// +kubebuilder:validation:Enum=all;debug;info;warn;error;none
	LogLevel *LogLevel `json:"logLevel,omitempty"`
	// nodeSelector constrains all openperouter pods (router, controller,
	// nodemarker, hostbridge) to nodes with matching labels.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// tolerations for all openperouter pods (router, controller, nodemarker,
	// hostbridge).
	// +optional
	// +listType=atomic
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// affinity scheduling rules for all openperouter pods (router, controller,
	// nodemarker, hostbridge).
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`
	// ovsSocketPath specifies the OVS database socket path. Defaults to standard OVS location if not specified.
	// +optional
	OVSSocketPath *string `json:"ovsSocketPath,omitempty"`
	// ovsRunDir specifies the OVS run directory to mount. This is the directory containing the OVS socket. (default: /var/run/openvswitch)
	// +optional
	OVSRunDir *string `json:"ovsRunDir,omitempty"`
	// healthProbePort specifies the port for the controller's health and readiness probes. (default: 9081)
	// +optional
	// +default=9081
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	HealthProbePort *int32 `json:"healthProbePort,omitempty"`
	// bgpListenLimit specifies the maximum number of dynamic BGP sessions the
	// underlay accepts via listen ranges (FRR `bgp listen limit`). (default: 65535)
	// +optional
	// +default=65535
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	BGPListenLimit *int32 `json:"bgpListenLimit,omitempty"`
	// controllerMaxReconcileBackoffSeconds specifies the maximum retry delay in seconds
	// after failed API reconciliation. When omitted, the controller uses its default rate limiter.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ControllerMaxReconcileBackoffSeconds *int32 `json:"controllerMaxReconcileBackoffSeconds,omitempty"`
	// routerMACPrefix is combined with each node index to generate the router MAC
	// shared by all L3VNI bridges on that node (for example, "02:00:00:00:00:00/32").
	// Supported by the kernel and Grout datapaths. Empty preserves existing MAC behavior.
	// +optional
	RouterMACPrefix *string `json:"routerMACPrefix,omitempty"`
	// datapath specifies the datapath to use. Allowed values are: kernel, grout. (default: kernel)
	// +optional
	// +default="kernel"
	// +kubebuilder:validation:Enum=kernel;grout
	Datapath *string `json:"datapath,omitempty"`
	// grout contains the settings of the grout dataplane. It is only used
	// when the datapath is grout.
	// +optional
	Grout *GroutConfiguration `json:"grout,omitempty"`
	// priorityClassName is the priority class of all OpenPERouter pods
	// (router, controller, nodemarker, hostbridge). Use system-node-critical,
	// or system-cluster-critical where cluster policy requires it.
	// +optional
	PriorityClassName *string `json:"priorityClassName,omitempty"`
	// resources overrides the resource requirements of the OpenPERouter
	// containers. A container left unset keeps the chart defaults.
	// +optional
	Resources *ContainerResources `json:"resources,omitempty"`
}

// ContainerResources holds the resource requirements of the OpenPERouter
// containers.
type ContainerResources struct {
	// controller is the controller container.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.claims) || self.claims.size() == 0",message="claims are not supported"
	Controller *corev1.ResourceRequirements `json:"controller,omitempty"`
	// nodemarker is the nodemarker container, which allocates node indexes.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.claims) || self.claims.size() == 0",message="claims are not supported"
	NodeMarker *corev1.ResourceRequirements `json:"nodemarker,omitempty"`
	// frr is the FRR container in router pods.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.claims) || self.claims.size() == 0",message="claims are not supported"
	FRR *corev1.ResourceRequirements `json:"frr,omitempty"`
	// reloader is the reloader container in router pods.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.claims) || self.claims.size() == 0",message="claims are not supported"
	Reloader *corev1.ResourceRequirements `json:"reloader,omitempty"`
}

// GroutConfiguration holds the settings of the grout dataplane.
type GroutConfiguration struct {
	// resources overrides the resource requirements of the grout container
	// in router pods. A container left unset keeps the chart defaults.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.claims) || self.claims.size() == 0",message="claims are not supported"
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// OpenPERouterStatus defines the observed state of OpenPERouter
type OpenPERouterStatus struct{}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// OpenPERouter is the Schema for the openperouters API
type OpenPERouter struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of OpenPERouter.
	// +optional
	//nolint:kubeapilinter
	Spec OpenPERouterSpec `json:"spec,omitzero"`
	// status defines the observed state of OpenPERouter.
	// +optional
	Status *OpenPERouterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// OpenPERouterList contains a list of OpenPERouter
type OpenPERouterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OpenPERouter `json:"items"`
}
