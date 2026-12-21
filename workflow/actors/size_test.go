package actors

import (
	"testing"

	"github.com/stretchr/testify/assert"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestSizeField(t *testing.T) {
	res := apiv1.ResourceRequirements{
		Requests: apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("1"), apiv1.ResourceMemory: resource.MustParse("1Gi")},
		Limits:   apiv1.ResourceList{apiv1.ResourceCPU: resource.MustParse("2")},
	}
	q, field, ok := SizeField(res, apiv1.ResourceCPU)
	assert.True(t, ok)
	assert.Equal(t, "limits", field)
	assert.Equal(t, "2", q.String(), "the limit, over the request")
	q, field, _ = SizeField(res, apiv1.ResourceMemory)
	assert.Equal(t, "requests", field)
	assert.Equal(t, "1Gi", q.String(), "the request, without a limit")
	_, _, ok = SizeField(res, "nvidia.com/gpu")
	assert.False(t, ok)
}
