// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"fmt"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	operatorapi "github.com/openperouter/openperouter/operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestParseChartResourceDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{})

	want := defaultContainerResourceRequests()
	containers := map[string]*v1.Container{
		"frr":        findContainer(specs[routerDaemonSetName], "frr"),
		"reloader":   findContainer(specs[routerDaemonSetName], "reloader"),
		"controller": findContainer(specs[controllerDaemonSetName], "controller"),
		"nodemarker": findContainer(specs[nodemarkerDeploymentName], "nodemarker"),
	}
	for name, container := range containers {
		g.Expect(container).ToNot(BeNil(), name)
		g.Expect(container.Resources.Requests).To(matchResourceQuantities(want[name]), "%s requests", name)
		g.Expect(container.Resources.Limits).To(BeEmpty(), "%s has limits by default", name)
	}
}

func TestParseChartPriorityClassName(t *testing.T) {
	g := NewGomegaWithT(t)
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{
		PriorityClassName: new("system-node-critical"),
	})

	for _, name := range []string{routerDaemonSetName, controllerDaemonSetName, nodemarkerDeploymentName} {
		g.Expect(specs).To(HaveKey(name))
		g.Expect(specs[name].PriorityClassName).To(Equal("system-node-critical"), name)
	}
}

func TestParseChartResourceOverrides(t *testing.T) {
	g := NewGomegaWithT(t)
	overridden := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: v1.ResourceList{v1.ResourceMemory: resource.MustParse("2Gi")},
	}
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{
		HealthProbePort: new(int32(9999)),
		Resources: &operatorapi.ContainerResources{
			Controller: &overridden,
			NodeMarker: &overridden,
			Reloader:   &overridden,
		},
	})

	overriddenContainers := map[string]*v1.Container{
		"controller": findContainer(specs[controllerDaemonSetName], "controller"),
		"nodemarker": findContainer(specs[nodemarkerDeploymentName], "nodemarker"),
		"reloader":   findContainer(specs[routerDaemonSetName], "reloader"),
	}
	for name, container := range overriddenContainers {
		g.Expect(container).ToNot(BeNil(), name)
		g.Expect(container.Resources.Requests).To(matchResourceQuantities(overridden.Requests), "%s requests", name)
		g.Expect(container.Resources.Limits).To(matchResourceQuantities(overridden.Limits), "%s limits", name)
	}

	frr := findContainer(specs[routerDaemonSetName], "frr")
	g.Expect(frr).ToNot(BeNil())
	g.Expect(frr.Resources.Requests).To(matchResourceQuantities(defaultFRRRequests()))

	controller := findContainer(specs[controllerDaemonSetName], "controller")
	g.Expect(controller.Args).To(ContainElement(ContainSubstring("9999")))
}

func TestParseChartResourceRequestsDoNotInheritDefaults(t *testing.T) {
	memoryLimit := v1.ResourceList{v1.ResourceMemory: resource.MustParse("2Gi")}
	memoryRequest := v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")}
	cpuRequest := v1.ResourceList{v1.ResourceCPU: resource.MustParse("200m")}
	tests := []struct {
		name         string
		resources    *operatorapi.ContainerResources
		workload     string
		container    string
		wantRequests v1.ResourceList
		wantLimits   v1.ResourceList
	}{
		{
			name: "missing requests map clears chart defaults",
			resources: &operatorapi.ContainerResources{
				Controller: &v1.ResourceRequirements{Limits: memoryLimit},
			},
			workload:   controllerDaemonSetName,
			container:  "controller",
			wantLimits: memoryLimit,
		},
		{
			name: "partial requests map clears omitted cpu request",
			resources: &operatorapi.ContainerResources{
				NodeMarker: &v1.ResourceRequirements{Requests: memoryRequest},
			},
			workload:     nodemarkerDeploymentName,
			container:    "nodemarker",
			wantRequests: memoryRequest,
		},
		{
			name: "partial requests map clears omitted memory request",
			resources: &operatorapi.ContainerResources{
				Reloader: &v1.ResourceRequirements{Requests: cpuRequest},
			},
			workload:     routerDaemonSetName,
			container:    "reloader",
			wantRequests: cpuRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{Resources: tt.resources})
			container := findContainer(specs[tt.workload], tt.container)

			g.Expect(container).ToNot(BeNil())
			g.Expect(container.Resources.Requests).To(matchResourceQuantities(tt.wantRequests), "requests")
			g.Expect(container.Resources.Limits).To(matchResourceQuantities(tt.wantLimits), "limits")
		})
	}
}

func TestParseChartResourceOverridesLeaveOtherContainersAtDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	controller := v1.ResourceRequirements{
		Limits: v1.ResourceList{v1.ResourceMemory: resource.MustParse("2Gi")},
	}
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{
		Resources: &operatorapi.ContainerResources{Controller: &controller},
	})

	defaults := defaultContainerResourceRequests()
	want := map[string]v1.ResourceRequirements{
		"controller": controller,
		"nodemarker": {Requests: defaults["nodemarker"]},
		"frr":        {Requests: defaults["frr"]},
		"reloader":   {Requests: defaults["reloader"]},
	}
	containers := map[string]*v1.Container{
		"controller": findContainer(specs[controllerDaemonSetName], "controller"),
		"nodemarker": findContainer(specs[nodemarkerDeploymentName], "nodemarker"),
		"frr":        findContainer(specs[routerDaemonSetName], "frr"),
		"reloader":   findContainer(specs[routerDaemonSetName], "reloader"),
	}
	for name, container := range containers {
		g.Expect(container).ToNot(BeNil(), name)
		g.Expect(container.Resources.Requests).To(matchResourceQuantities(want[name].Requests), "%s requests", name)
		g.Expect(container.Resources.Limits).To(matchResourceQuantities(want[name].Limits), "%s limits", name)
	}
}

// defaultGroutResources mirrors the grout resources shipped in the chart's
// values.yaml.
func defaultGroutResources() v1.ResourceRequirements {
	return v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("250m"),
			v1.ResourceMemory: resource.MustParse("512Mi"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("500m"),
			v1.ResourceMemory: resource.MustParse("2Gi"),
		},
	}
}

func TestParseChartGroutResourceDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{Datapath: new(groutDatapath)})

	grout := findContainer(specs[routerDaemonSetName], groutContainerName)
	g.Expect(grout).ToNot(BeNil())
	want := defaultGroutResources()
	g.Expect(grout.Resources.Requests).To(matchResourceQuantities(want.Requests))
	g.Expect(grout.Resources.Limits).To(matchResourceQuantities(want.Limits))
}

func TestParseChartGroutResourceOverrides(t *testing.T) {
	overridden := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:                   resource.MustParse("1"),
			v1.ResourceMemory:                resource.MustParse("1Gi"),
			v1.ResourceName("hugepages-2Mi"): resource.MustParse("2Gi"),
		},
		Limits: v1.ResourceList{v1.ResourceMemory: resource.MustParse("4Gi")},
	}
	g := NewGomegaWithT(t)
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{
		Datapath: new(groutDatapath),
		Grout:    &operatorapi.GroutConfiguration{Resources: &overridden},
	})

	grout := findContainer(specs[routerDaemonSetName], groutContainerName)
	g.Expect(grout).ToNot(BeNil())
	g.Expect(grout.Resources.Requests).To(matchResourceQuantities(overridden.Requests))
	// limits deep-merge with the chart defaults, like any other helm value.
	wantLimits := defaultGroutResources().Limits.DeepCopy()
	wantLimits[v1.ResourceMemory] = resource.MustParse("4Gi")
	g.Expect(grout.Resources.Limits).To(matchResourceQuantities(wantLimits))

	// The other containers keep the chart defaults.
	frr := findContainer(specs[routerDaemonSetName], "frr")
	g.Expect(frr).ToNot(BeNil())
	g.Expect(frr.Resources.Requests).To(matchResourceQuantities(defaultFRRRequests()))
}

func TestParseChartGroutResourceRequestsDoNotInheritDefaults(t *testing.T) {
	// A requests-only override replaces the default requests, while the
	// default limits are kept, like any other helm value.
	requests := v1.ResourceList{
		v1.ResourceMemory:                resource.MustParse("512Mi"),
		v1.ResourceName("hugepages-2Mi"): resource.MustParse("1Gi"),
	}
	g := NewGomegaWithT(t)
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{
		Datapath: new(groutDatapath),
		Grout: &operatorapi.GroutConfiguration{
			Resources: &v1.ResourceRequirements{Requests: requests},
		},
	})

	grout := findContainer(specs[routerDaemonSetName], groutContainerName)
	g.Expect(grout).ToNot(BeNil())
	g.Expect(grout.Resources.Requests).To(matchResourceQuantities(requests))
	g.Expect(grout.Resources.Limits).To(matchResourceQuantities(defaultGroutResources().Limits))
}

func TestParseChartGroutResourcesWithKernelDatapath(t *testing.T) {
	// Grout overrides are inert on the kernel datapath, but must not break
	// the chart rendering.
	g := NewGomegaWithT(t)
	specs := renderPodSpecs(g, operatorapi.OpenPERouterSpec{
		Grout: &operatorapi.GroutConfiguration{
			Resources: &v1.ResourceRequirements{
				Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("1Gi")},
			},
		},
	})

	g.Expect(findContainer(specs[routerDaemonSetName], groutContainerName)).To(BeNil())
}

// renderPodSpecs renders the chart through the operator and returns pod specs
// keyed by workload name.
func renderPodSpecs(g Gomega, spec operatorapi.OpenPERouterSpec) map[string]v1.PodSpec {
	chart, err := NewChart(testChartPath, openperouterChartName, openperouterTestNamespace, testKubeVersion)
	g.Expect(err).To(Succeed())
	openperouter := &operatorapi.OpenPERouter{
		ObjectMeta: metav1.ObjectMeta{Name: "openperouter", Namespace: openperouterTestNamespace},
		Spec:       spec,
	}
	objects, err := chart.Objects(defaultEnvConfig, openperouter)
	g.Expect(err).To(Succeed())

	specs := map[string]v1.PodSpec{}
	for _, object := range objects {
		switch object.GetKind() {
		case daemonSetKind:
			daemonSet := appsv1.DaemonSet{}
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(object.UnstructuredContent(), &daemonSet)).To(Succeed())
			specs[object.GetName()] = daemonSet.Spec.Template.Spec
		case deploymentKind:
			deployment := appsv1.Deployment{}
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(object.UnstructuredContent(), &deployment)).To(Succeed())
			specs[object.GetName()] = deployment.Spec.Template.Spec
		}
	}
	g.Expect(specs).To(HaveKey(routerDaemonSetName))
	g.Expect(specs).To(HaveKey(controllerDaemonSetName))
	g.Expect(specs).To(HaveKey(nodemarkerDeploymentName))
	// OLM deploys the webhook and manages its certificates.
	g.Expect(specs).ToNot(HaveKey(webhookDeploymentName))
	g.Expect(specs).ToNot(HaveKey(certControllerDeploymentName))
	return specs
}

func findContainer(spec v1.PodSpec, name string) *v1.Container {
	for index := range spec.Containers {
		if spec.Containers[index].Name == name {
			return &spec.Containers[index]
		}
	}
	return nil
}

func defaultFRRRequests() v1.ResourceList {
	return v1.ResourceList{
		v1.ResourceCPU:    resource.MustParse("250m"),
		v1.ResourceMemory: resource.MustParse("256Mi"),
	}
}

func defaultContainerResourceRequests() map[string]v1.ResourceList {
	return map[string]v1.ResourceList{
		"controller": {v1.ResourceCPU: resource.MustParse("250m"), v1.ResourceMemory: resource.MustParse("256Mi")},
		"nodemarker": {v1.ResourceCPU: resource.MustParse("100m"), v1.ResourceMemory: resource.MustParse("128Mi")},
		"frr":        defaultFRRRequests(),
		"reloader":   {v1.ResourceCPU: resource.MustParse("100m"), v1.ResourceMemory: resource.MustParse("128Mi")},
	}
}

func matchResourceQuantities(expected v1.ResourceList) types.GomegaMatcher {
	return WithTransform(resourceQuantities, ConsistOf(resourceQuantities(expected)))
}

func resourceQuantities(resources v1.ResourceList) []string {
	quantities := make([]string, 0, len(resources))
	for name, quantity := range resources {
		quantities = append(quantities, fmt.Sprintf("%s=%s", name, quantity.String()))
	}
	slices.Sort(quantities)
	return quantities
}
