package clustertemplate

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestUnmarshalCWFT(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cwfts, err := os.ReadFile("testdata/util/cluster-workflow-templates.yaml")
	require.NoError(t, err)
	clusterwfts, err := unmarshalClusterWorkflowTemplates(ctx, cwfts, false)
	require.NoError(t, err)
	assert.Len(t, clusterwfts, 2)
}
