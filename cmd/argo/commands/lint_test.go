package commands

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func Test_OfflineLint(t *testing.T) {
	var err error
	dir := "testdata/lint/references"
	wftmplPath := "testdata/lint/references/subdir/wftmpl.yaml"
	clusterWftmplPath := "testdata/lint/references/subdir/cluster-workflow-template.yaml"
	workflowPath := "testdata/lint/references/subdir/workflow.yaml"

	t.Run("linting a workflow missing references", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowPath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.True(t, fatal, "should have exited")
	})

	t.Run("linting a workflow missing a workflow template ref", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowPath, clusterWftmplPath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.True(t, fatal, "should have exited")
	})

	t.Run("linting a workflow missing a cluster workflow template ref", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowPath, wftmplPath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.True(t, fatal, "should have exited")
	})

	t.Run("linting a workflow template on its own", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{wftmplPath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})

	t.Run("linting a cluster workflow template on its own", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{clusterWftmplPath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})

	t.Run("linting a workflow and templates", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowPath, wftmplPath, clusterWftmplPath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})

	t.Run("linting a directory", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{dir}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})

	t.Run("linting one file from stdin", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		oldStdin := os.Stdin
		defer func() { os.Stdin = oldStdin }() // Restore original Stdin
		os.Stdin, err = os.Open(clusterWftmplPath)
		require.NoError(t, err)
		defer func() { _ = os.Stdin.Close() }()

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowPath, wftmplPath, "-"}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})

	workflowCaseSensitivePath := "testdata/lint/workflow-case-sensitive.yaml"

	t.Run("linting a workflow with case sensitive fields and strict enabled", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowCaseSensitivePath}, true, nil, "pretty", true)

		require.NoError(t, err)
		assert.True(t, fatal, "should have exited")
	})

	t.Run("linting a workflow with case sensitive fields and strict disabled", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })

		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowCaseSensitivePath}, true, nil, "pretty", false)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})

	workflowMultiDocsPath := "testdata/lint/workflow-multi-docs.yaml"

	t.Run("linting a workflow in multi-documents yaml", func(t *testing.T) {
		defer func() { logging.SetExitFunc(nil) }()
		var fatal bool
		logging.SetExitFunc(func(int) { fatal = true })
		ctx := logging.TestContext(t.Context())
		err = runLint(ctx, []string{workflowMultiDocsPath}, true, nil, "pretty", false)

		require.NoError(t, err)
		assert.False(t, fatal, "should not have exited")
	})
}
