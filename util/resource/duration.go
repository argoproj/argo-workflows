package resource

import (
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func DurationForPod(pod *corev1.Pod) wfv1.ResourcesDuration {
	summaries := Summaries{}
	// Pod-level resources are a single budget shared by all containers, so they are
	// attributed once — to the first container that declares no resources of its
	// own — rather than to every such container, which would multiply the one
	// budget by the number of containers.
	podLevelAttributed := false
	for _, c := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
		// Initialize summaries with default limits for CPU and memory.
		summaries[c.Name] = Summary{ResourceList: map[corev1.ResourceName]resource.Quantity{
			// https://medium.com/@betz.mark/understanding-resource-limits-in-kubernetes-cpu-time-9eff74d3161b
			corev1.ResourceCPU: resource.MustParse("100m"),
			// https://medium.com/@betz.mark/understanding-resource-limits-in-kubernetes-memory-6b41e9a955f9
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		}}
		if pod.Spec.Resources != nil && !podLevelAttributed && len(c.Resources.Limits)+len(c.Resources.Requests) == 0 {
			maps.Copy(summaries[c.Name].ResourceList, pod.Spec.Resources.Limits)
			maps.Copy(summaries[c.Name].ResourceList, pod.Spec.Resources.Requests)
			podLevelAttributed = true
		}
		// Update with user-configured resources (falls back to limits as == requests, same as Kubernetes).
		maps.Copy(summaries[c.Name].ResourceList, c.Resources.Limits)
		maps.Copy(summaries[c.Name].ResourceList, c.Resources.Requests)
	}
	for _, c := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
		summaries[c.Name] = Summary{ResourceList: summaries[c.Name].ResourceList, ContainerState: c.State}
	}
	return summaries.Duration()
}

// DurationForActor returns the resources duration of an actor step: the
// actor's CPU and memory times the time from startedAt to finishedAt.
// Requests win over limits, as for a container. resources must already carry
// the defaults the actor was created with. Time the actor spends suspended
// between steps is not counted, since only the step's own run is passed in.
// EXPERIMENTAL and not yet functional. See
// https://github.com/argoproj/argo-workflows/issues/00000
func DurationForActor(resources corev1.ResourceRequirements, startedAt, finishedAt time.Time) wfv1.ResourcesDuration {
	size := corev1.ResourceList{}
	for _, list := range []corev1.ResourceList{resources.Limits, resources.Requests} {
		for _, n := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if q, ok := list[n]; ok {
				size[n] = q
			}
		}
	}
	return Summaries{"actor": Summary{
		ResourceList: size,
		ContainerState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			StartedAt:  metav1.NewTime(startedAt),
			FinishedAt: metav1.NewTime(finishedAt),
		}},
	}}.Duration()
}
