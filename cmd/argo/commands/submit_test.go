package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/common"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	workflowmocks "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow/mocks"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func Test_submitWorkflows(t *testing.T) {
	t.Run("Submit workflow with invalid options", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		ctx := logging.TestContext(t.Context())
		err := submitWorkflows(ctx, c, "argo", []wfv1.Workflow{}, &wfv1.SubmitOpts{}, &common.CliSubmitOpts{Watch: true, Wait: true})
		require.Error(t, err, "--wait cannot be combined with --watch")
	})
	t.Run("Submit without providing workflow", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		ctx := logging.TestContext(t.Context())
		err := submitWorkflows(ctx, c, "argo", []wfv1.Workflow{}, &wfv1.SubmitOpts{}, &common.CliSubmitOpts{})
		require.Error(t, err, "No Workflow found in given files")
	})
	t.Run("Submit workflow with priority set in spec", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		priority := int32(70)
		workflow := wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "argo"}, Spec: wfv1.WorkflowSpec{Priority: &priority}}

		c.On("CreateWorkflow", mock.Anything, mock.Anything).Return(&wfv1.Workflow{}, nil)
		ctx := logging.TestContext(t.Context())
		err := submitWorkflows(ctx, c, "argo", []wfv1.Workflow{workflow}, &wfv1.SubmitOpts{}, &common.CliSubmitOpts{})

		require.NoError(t, err)
		arg := c.Mock.Calls[0].Arguments[1]
		wfC, ok := arg.(*workflowpkg.WorkflowCreateRequest)
		if !ok {
			assert.Fail(t, "type is not WorkflowCreateRequest")
		}
		assert.Equal(t, priority, *wfC.Workflow.Spec.Priority)
	})

	t.Run("Submit workflow with priority set from cli", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		priority := int32(70)
		workflow := wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "argo"}, Spec: wfv1.WorkflowSpec{Priority: &priority}}

		priorityCLI := int32(100)
		cliSubmitOpts := common.CliSubmitOpts{Priority: &priorityCLI}

		c.On("CreateWorkflow", mock.Anything, mock.Anything).Return(&wfv1.Workflow{}, nil)
		ctx := logging.TestContext(t.Context())
		err := submitWorkflows(ctx, c, "argo", []wfv1.Workflow{workflow}, &wfv1.SubmitOpts{}, &cliSubmitOpts)

		require.NoError(t, err)
		arg := c.Mock.Calls[0].Arguments[1]
		wfC, ok := arg.(*workflowpkg.WorkflowCreateRequest)
		if !ok {
			assert.Fail(t, "type is not WorkflowCreateRequest")
		}
		assert.Equal(t, priorityCLI, *wfC.Workflow.Spec.Priority)
	})
}

func Test_parseInputArtifacts(t *testing.T) {
	tests := []struct {
		name    string
		values  []string
		want    []inputArtifact
		wantErr string
	}{
		{name: "name and path", values: []string{"my-artifact=./data.csv"}, want: []inputArtifact{{Name: "my-artifact", Path: "./data.csv"}}},
		{name: "several keep their order", values: []string{"b=./b.csv", "a=./a.csv"}, want: []inputArtifact{{Name: "b", Path: "./b.csv"}, {Name: "a", Path: "./a.csv"}}},
		{name: "path containing =", values: []string{"my-artifact=./a=b.csv"}, want: []inputArtifact{{Name: "my-artifact", Path: "./a=b.csv"}}},
		{name: "none", values: nil, want: nil},
		{name: "missing =", values: []string{"my-artifact"}, wantErr: "NAME=PATH"},
		{name: "empty name", values: []string{"=./data.csv"}, wantErr: "NAME=PATH"},
		{name: "empty path", values: []string{"my-artifact="}, wantErr: "NAME=PATH"},
		{name: "repeated name", values: []string{"my-artifact=./a.csv", "my-artifact=./b.csv"}, wantErr: "more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseInputArtifacts(tt.values)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewSubmitCommand_inputArtifactArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "with --from", args: []string{"--from", "wftmpl/my-wftmpl", "--input-artifact", "my-artifact=./data.csv"}},
		{name: "without --from", args: []string{"--input-artifact", "my-artifact=./data.csv", "my-wf.yaml"}, wantErr: "--from"},
		{name: "malformed", args: []string{"--from", "wftmpl/my-wftmpl", "--input-artifact", "my-artifact"}, wantErr: "NAME=PATH"},
		{name: "repeated name", args: []string{"--from", "wftmpl/my-wftmpl", "--input-artifact", "my-artifact=./a.csv", "--input-artifact", "my-artifact=./b.csv"}, wantErr: "more than once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := NewSubmitCommand()
			require.NoError(t, cmd.ParseFlags(tt.args))

			err := cmd.Args(cmd, cmd.Flags().Args())

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

type recordedUpload struct {
	namespace, workflowTemplateName, artifactName, filename, content string
}

type fakeInputArtifactUploader struct {
	uploads []recordedUpload
	err     error
}

func (f *fakeInputArtifactUploader) UploadInputArtifact(_ context.Context, namespace, workflowTemplateName, artifactName, filename string, content io.Reader) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	data, err := io.ReadAll(content)
	if err != nil {
		return "", err
	}
	f.uploads = append(f.uploads, recordedUpload{namespace, workflowTemplateName, artifactName, filename, string(data)})
	return fmt.Sprintf("uploads/%s/uuid-%d/%s", namespace, len(f.uploads), filename), nil
}

func (f *fakeInputArtifactUploader) newUploader() (apiclient.InputArtifactUploader, error) {
	return f, nil
}

func noArgoServer() (apiclient.InputArtifactUploader, error) {
	return nil, apiclient.ErrNoArgoServer
}

func writeTestFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func nameOutput() *common.CliSubmitOpts {
	return &common.CliSubmitOpts{Output: common.NewPrintWorkflowOutputValue("name")}
}

func Test_submitWorkflowFromResource_inputArtifacts(t *testing.T) {
	submitted := &wfv1.Workflow{ObjectMeta: metav1.ObjectMeta{Name: "my-wf"}}

	t.Run("uploads every file, then submits with each artifact pointing at its uploaded key", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		uploader := &fakeInputArtifactUploader{}
		uploadsAtSubmit := -1
		c.On("SubmitWorkflow", mock.Anything, mock.Anything).Run(func(mock.Arguments) { uploadsAtSubmit = len(uploader.uploads) }).Return(submitted, nil)
		first := writeTestFile(t, "first.csv", "a,b\n1,2\n")
		second := writeTestFile(t, "second.txt", "hello")

		err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, uploader.newUploader, "argo", "wftmpl/my-wftmpl",
			[]inputArtifact{{Name: "first", Path: first}, {Name: "second", Path: second}}, &wfv1.SubmitOpts{}, nameOutput())

		require.NoError(t, err)
		assert.Equal(t, []recordedUpload{
			{"argo", "my-wftmpl", "first", "first.csv", "a,b\n1,2\n"},
			{"argo", "my-wftmpl", "second", "second.txt", "hello"},
		}, uploader.uploads)
		assert.Equal(t, 2, uploadsAtSubmit)
		req := c.Calls[0].Arguments[1].(*workflowpkg.WorkflowSubmitRequest)
		assert.Equal(t, "my-wftmpl", req.ResourceName)
		assert.Equal(t, []string{"first=uploads/argo/uuid-1/first.csv", "second=uploads/argo/uuid-2/second.txt"}, req.SubmitOptions.Artifacts)
	})

	t.Run("submits without an Argo Server when no input artifact is given", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		c.On("SubmitWorkflow", mock.Anything, mock.Anything).Return(submitted, nil)

		err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, noArgoServer, "argo", "wftmpl/my-wftmpl", nil, &wfv1.SubmitOpts{}, nameOutput())

		require.NoError(t, err)
		req := c.Calls[0].Arguments[1].(*workflowpkg.WorkflowSubmitRequest)
		assert.Empty(t, req.SubmitOptions.Artifacts)
	})

	t.Run("needs an Argo Server to upload to", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		path := writeTestFile(t, "data.csv", "x")

		err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, noArgoServer, "argo", "wftmpl/my-wftmpl",
			[]inputArtifact{{Name: "my-artifact", Path: path}}, &wfv1.SubmitOpts{}, nameOutput())

		require.ErrorIs(t, err, apiclient.ErrNoArgoServer)
		require.ErrorContains(t, err, "--input-artifact")
		c.AssertNotCalled(t, "SubmitWorkflow", mock.Anything, mock.Anything)
	})

	t.Run("does not submit when an upload fails", func(t *testing.T) {
		c := &workflowmocks.WorkflowServiceClient{}
		uploadErr := errors.New("413 Request Entity Too Large")
		uploader := &fakeInputArtifactUploader{err: uploadErr}
		path := writeTestFile(t, "data.csv", "x")

		err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, uploader.newUploader, "argo", "wftmpl/my-wftmpl",
			[]inputArtifact{{Name: "my-artifact", Path: path}}, &wfv1.SubmitOpts{}, nameOutput())

		require.ErrorIs(t, err, uploadErr)
		c.AssertNotCalled(t, "SubmitWorkflow", mock.Anything, mock.Anything)
	})

	for name, unusable := range map[string]func(t *testing.T) string{
		"is missing":           func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.csv") },
		"is not a normal file": func(t *testing.T) string { return t.TempDir() },
	} {
		t.Run("uploads nothing when a later file "+name, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			uploader := &fakeInputArtifactUploader{}
			first := writeTestFile(t, "first.csv", "x")

			err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, uploader.newUploader, "argo", "wftmpl/my-wftmpl",
				[]inputArtifact{{Name: "first", Path: first}, {Name: "second", Path: unusable(t)}}, &wfv1.SubmitOpts{}, nameOutput())

			require.ErrorContains(t, err, "second")
			assert.Empty(t, uploader.uploads)
			c.AssertNotCalled(t, "SubmitWorkflow", mock.Anything, mock.Anything)
		})
	}

	for _, resource := range []string{"cwftmpl/my-cwftmpl", "clusterworkflowtemplate/my-cwftmpl", "cronwf/my-cron-wf"} {
		t.Run("rejects "+resource, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			uploader := &fakeInputArtifactUploader{}
			path := writeTestFile(t, "data.csv", "x")

			err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, uploader.newUploader, "argo", resource,
				[]inputArtifact{{Name: "my-artifact", Path: path}}, &wfv1.SubmitOpts{}, nameOutput())

			require.ErrorContains(t, err, "only --from wftmpl/NAME")
			assert.Empty(t, uploader.uploads)
			c.AssertNotCalled(t, "SubmitWorkflow", mock.Anything, mock.Anything)
		})
	}

	for name, submitOpts := range map[string]wfv1.SubmitOpts{
		"--dry-run":        {DryRun: true},
		"--server-dry-run": {ServerDryRun: true},
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			uploader := &fakeInputArtifactUploader{}
			path := writeTestFile(t, "data.csv", "x")

			err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, uploader.newUploader, "argo", "wftmpl/my-wftmpl",
				[]inputArtifact{{Name: "my-artifact", Path: path}}, &submitOpts, nameOutput())

			require.ErrorContains(t, err, name)
			assert.Empty(t, uploader.uploads)
			c.AssertNotCalled(t, "SubmitWorkflow", mock.Anything, mock.Anything)
		})
	}

	for _, kind := range []string{"wftmpl", "workflowtemplate", "workflowtemplates", "WorkflowTemplate"} {
		t.Run("accepts "+kind, func(t *testing.T) {
			c := &workflowmocks.WorkflowServiceClient{}
			c.On("SubmitWorkflow", mock.Anything, mock.Anything).Return(submitted, nil)
			uploader := &fakeInputArtifactUploader{}
			path := writeTestFile(t, "data.csv", "x")

			err := submitWorkflowFromResource(logging.TestContext(t.Context()), c, uploader.newUploader, "argo", kind+"/my-wftmpl",
				[]inputArtifact{{Name: "my-artifact", Path: path}}, &wfv1.SubmitOpts{}, nameOutput())

			require.NoError(t, err)
			assert.Len(t, uploader.uploads, 1)
			req := c.Calls[0].Arguments[1].(*workflowpkg.WorkflowSubmitRequest)
			assert.Equal(t, kind, req.ResourceKind)
			assert.Equal(t, []string{"my-artifact=uploads/argo/uuid-1/data.csv"}, req.SubmitOptions.Artifacts)
		})
	}
}
