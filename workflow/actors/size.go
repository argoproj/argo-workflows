package actors

import (
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// SizeField returns how much of the resource name an actor template's
// resources ask for: the limit, else the request, with the field it came
// from, "limits" or "requests", or false if they set neither.
func SizeField(res apiv1.ResourceRequirements, name apiv1.ResourceName) (resource.Quantity, string, bool) {
	if q, ok := res.Limits[name]; ok {
		return q, "limits", true
	}
	if q, ok := res.Requests[name]; ok {
		return q, "requests", true
	}
	return resource.Quantity{}, "", false
}

// ResourcesOf is the size an actor template's resources ask for, by
// SizeField. A size they do not set is zero, which the namespace's default
// size replaces (config.ActorLimits.Size).
func ResourcesOf(res apiv1.ResourceRequirements) Resources {
	cpu, _, _ := SizeField(res, apiv1.ResourceCPU)
	memory, _, _ := SizeField(res, apiv1.ResourceMemory)
	return Resources{CPU: cpu, Memory: memory}
}
