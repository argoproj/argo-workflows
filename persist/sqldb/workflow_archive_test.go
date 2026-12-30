package sqldb

import (
	"encoding/json"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	sutils "github.com/argoproj/argo-workflows/v4/server/utils"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestCountWorkflowsPagination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Testcontainers are not supported on Windows")
	}
	ctx := logging.TestContext(t.Context())
	proxy := setupPostgresSession(t, "test", "argo_workflows")
	archive := NewWorkflowArchive(proxy, "test", "", instanceid.NewService(""))
	sql := proxy.Session(ctx).SQL()
	_, err := sql.Exec(`INSERT INTO argo_archived_workflows
		(clustername, instanceid, uid, name, namespace, phase, startedat, finishedat, workflow)
		SELECT 'test', '', i::text, 'wf-' || i, 'default', 'Succeeded', now(), now(), '{}'
		FROM generate_series(1, 1200) AS i`)
	require.NoError(t, err)
	_, err = sql.Exec(`INSERT INTO argo_archived_workflows_labels (clustername, uid, name, value)
		SELECT 'test', i::text, 'env', 'prod' FROM generate_series(1, 300) AS i`)
	require.NoError(t, err)

	// The server subtracts the offset and page length from the full matching total.
	for _, offset := range []int{0, 999, 1000, 1200} {
		total, err := archive.CountWorkflows(ctx, sutils.ListOptions{Limit: 250, Offset: offset})
		require.NoError(t, err)
		assert.Equal(t, int64(1200), total, "offset %d", offset)
	}
	filtered := sutils.ListOptions{Limit: 100, LabelRequirements: requirements("env=prod")}
	for _, offset := range []int{0, 100, 200, 300} {
		total, err := archive.CountWorkflows(ctx, filtered.WithOffset(offset))
		require.NoError(t, err)
		assert.Equal(t, int64(300), total, "filtered offset %d", offset)
	}
}

func Test_archivedWorkflowMetadata_argumentsUnmarshal(t *testing.T) {
	tests := []struct {
		name          string
		argumentsJSON string
		wantParams    int
		wantFirstName string
	}{
		{
			name:          "empty arguments",
			argumentsJSON: `{}`,
			wantParams:    0,
		},
		{
			name:          "with parameters",
			argumentsJSON: `{"parameters":[{"name":"message","value":"hello world"},{"name":"env","value":"production"}]}`,
			wantParams:    2,
			wantFirstName: "message",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := archivedWorkflowMetadata{Arguments: tt.argumentsJSON}
			arguments := wfv1.Arguments{}
			err := json.Unmarshal([]byte(md.Arguments), &arguments)
			require.NoError(t, err)
			assert.Len(t, arguments.Parameters, tt.wantParams)
			if tt.wantParams > 0 {
				assert.Equal(t, tt.wantFirstName, arguments.Parameters[0].Name)
			}
		})
	}
}
