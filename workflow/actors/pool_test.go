package actors

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

func TestPoolOf(t *testing.T) {
	wf := map[string]string{common.AnnotationKeyActorPool: "big"}
	tmpl := map[string]string{common.AnnotationKeyActorPool: "gpu"}
	assert.Empty(t, PoolOf(nil, nil))
	assert.Equal(t, "big", PoolOf(wf, nil))
	assert.Equal(t, "gpu", PoolOf(nil, tmpl))
	assert.Equal(t, "gpu", PoolOf(wf, tmpl), "the template's wins")
}
