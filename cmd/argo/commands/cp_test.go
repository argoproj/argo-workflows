package commands

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	"github.com/argoproj/argo-workflows/v4/pkg/apiclient"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestNewArtifactHTTPClient(t *testing.T) {
	t.Run("configures TLS", func(t *testing.T) {
		client, err := newArtifactHTTPClient(apiclient.ArgoServerOpts{InsecureSkipVerify: true})
		require.NoError(t, err)
		transport, ok := client.Transport.(*http.Transport)
		require.True(t, ok)
		assert.True(t, transport.TLSClientConfig.InsecureSkipVerify)
		assert.Equal(t, uint16(tls.VersionTLS12), transport.TLSClientConfig.MinVersion)
	})

	t.Run("rejects incomplete client certificate pair", func(t *testing.T) {
		client, err := newArtifactHTTPClient(apiclient.ArgoServerOpts{ClientCert: "client.crt"})
		require.ErrorContains(t, err, "requires both clientCert and clientKey")
		assert.Nil(t, client)
	})
}

// cpWorkflow returns a workflow with one node holding one output artifact.
func cpWorkflow(nodeID, templateName, artifactName, key string) *wfv1.Workflow {
	return &wfv1.Workflow{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wf", Namespace: "argo"},
		Status: wfv1.WorkflowStatus{Nodes: wfv1.Nodes{nodeID: {
			ID:           nodeID,
			Name:         "my-wf",
			TemplateName: templateName,
			Outputs: &wfv1.Outputs{Artifacts: wfv1.Artifacts{{
				Name:             artifactName,
				ArtifactLocation: wfv1.ArtifactLocation{S3: &wfv1.S3Artifact{Key: key}},
			}}},
		}}},
	}
}

// runCp runs `argo cp my-wf <base>/out <args>` against a fake argo-server
// that serves wf and answers every artifact request with "payload". It
// returns base and the artifact request paths the server received.
func runCp(t *testing.T, wf *wfv1.Workflow, setup func(base string), args ...string) (string, []string, error) {
	t.Helper()
	var mu sync.Mutex
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/workflows/argo/my-wf":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(wf)
		case strings.HasPrefix(r.URL.Path, "/artifacts/"):
			mu.Lock()
			requested = append(requested, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte("payload"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	saved := client.ArgoServerOpts
	t.Cleanup(func() { client.ArgoServerOpts = saved })
	client.ArgoServerOpts = apiclient.ArgoServerOpts{URL: strings.TrimPrefix(srv.URL, "http://"), HTTP1: true}
	t.Setenv("ARGO_TOKEN", "Bearer test")
	t.Setenv("ARGO_NAMESPACE", "argo")

	base := t.TempDir()
	if setup != nil {
		setup(base)
	}
	cmd := NewCpCommand()
	cmd.SetArgs(append([]string{"my-wf", filepath.Join(base, "out")}, args...))
	cmd.SetContext(logging.TestContext(t.Context()))
	err := cmd.Execute()
	mu.Lock()
	defer mu.Unlock()
	return base, requested, err
}

// assertOnlyOut fails if anything other than "out" was created in base.
func assertOnlyOut(t *testing.T, base string, allowed ...string) {
	t.Helper()
	entries, err := os.ReadDir(base)
	require.NoError(t, err)
	for _, e := range entries {
		assert.Contains(t, append([]string{"out"}, allowed...), e.Name(), "wrote outside the output directory")
	}
}

func TestCpWritesInsideOutputDirectory(t *testing.T) {
	base, requested, err := runCp(t, cpWorkflow("my-wf-123", "main", "my-art", "my-wf/my-wf-123/result.txt"), nil)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(base, "out", "argo", "my-wf", "my-wf-123", "outputs", "my-art", "result.txt"))
	require.NoError(t, err)
	assert.Equal(t, "payload", string(got))
	assert.Equal(t, []string{"/artifacts/argo/my-wf/my-wf-123/my-art"}, requested)
	assertOnlyOut(t, base)
}

func TestCpEscapesArtifactRequestPath(t *testing.T) {
	// --path {nodeId} keeps the artifact name out of the local path: "?" is
	// not a valid file name character on Windows.
	_, requested, err := runCp(t, cpWorkflow("my-wf-123", "main", "a?b#c", "k/result.txt"), nil, "--path", "{nodeId}")
	require.NoError(t, err)
	assert.Equal(t, []string{"/artifacts/argo/my-wf/my-wf-123/a?b#c"}, requested)
}

// TestCpRejectsPathTraversal covers GHSA-p429-p3xf-qj3j: workflow-controlled
// names must not move the write outside the output directory, or onto another
// artifact's path inside it. Each case asserts the error, so it shows which
// defense stopped the write.
func TestCpRejectsPathTraversal(t *testing.T) {
	tests := []struct {
		name    string
		wf      *wfv1.Workflow
		setup   func(base string)
		args    []string
		wantErr string
		windows bool // the case is a traversal only where "\" is a separator
	}{
		{
			name:    "artifact name",
			wf:      cpWorkflow("my-wf-123", "main", "../../../../../escape", "k/result.txt"),
			wantErr: "unsafe artifactName",
		},
		{
			// Resolves inside the output directory, so only the
			// per-element check stops it overwriting another node's file.
			name:    "artifact name pointing at another node",
			wf:      cpWorkflow("my-wf-123", "main", "../../../other-node/outputs/x", "k/result.txt"),
			wantErr: "unsafe artifactName",
		},
		{
			name:    "node ID",
			wf:      cpWorkflow("../../../escape", "main", "my-art", "k/result.txt"),
			wantErr: "unsafe nodeId",
		},
		{
			name:    "template name",
			wf:      cpWorkflow("my-wf-123", "../escape", "my-art", "k/result.txt"),
			args:    []string{"--path", "{templateName}/{artifactName}"},
			wantErr: "unsafe templateName",
		},
		{
			name:    "backslash in artifact name",
			wf:      cpWorkflow("my-wf-123", "main", `..\..\..\..\..\escape`, "k/result.txt"),
			wantErr: "unsafe artifactName",
			windows: true,
		},
		{
			name:    "backslash in file name from key",
			wf:      cpWorkflow("my-wf-123", "main", "my-art", `k/..\..\..\..\..\..\..\escape`),
			wantErr: "unsafe file name",
			windows: true,
		},
		{
			// Defense in depth: the old code failed here too, with "is a
			// directory".
			name:    "file name from key",
			wf:      cpWorkflow("my-wf-123", "main", "my-art", "k/.."),
			wantErr: "unsafe file name",
		},
		{
			name:    "--path leaves the output directory",
			wf:      cpWorkflow("my-wf-123", "main", "my-art", "k/result.txt"),
			args:    []string{"--path", "../escape/{artifactName}"},
			wantErr: "must stay inside the output directory",
		},
		{
			name: "symlink inside the output directory",
			wf:   cpWorkflow("my-wf-123", "main", "my-art", "k/result.txt"),
			setup: func(base string) {
				require.NoError(t, os.MkdirAll(filepath.Join(base, "escape"), 0o755))
				require.NoError(t, os.MkdirAll(filepath.Join(base, "out", "argo", "my-wf", "my-wf-123"), 0o755))
				require.NoError(t, os.Symlink(filepath.Join(base, "escape"), filepath.Join(base, "out", "argo", "my-wf", "my-wf-123", "outputs")))
			},
			wantErr: "path escapes from parent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.windows && runtime.GOOS != "windows" {
				t.Skip("a backslash is an ordinary file name character here; see TestCpKeepsBackslashFileNames")
			}
			base, _, err := runCp(t, tt.wf, tt.setup, tt.args...)
			if tt.setup != nil {
				entries, readErr := os.ReadDir(filepath.Join(base, "escape"))
				require.NoError(t, readErr)
				assert.Empty(t, entries, "wrote through the symlink")
				assertOnlyOut(t, base, "escape")
			} else {
				assertOnlyOut(t, base)
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// TestCpKeepsBackslashFileNames checks that a backslash in a key still makes
// an ordinary file name where it is not a path separator, as before the fix.
func TestCpKeepsBackslashFileNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash is a path separator on Windows")
	}
	base, _, err := runCp(t, cpWorkflow("my-wf-123", "main", "my-art", `k/a\b.txt`), nil)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(base, "out", "argo", "my-wf", "my-wf-123", "outputs", "my-art", `a\b.txt`))
	require.NoError(t, err)
	assert.Equal(t, "payload", string(got))
}

func TestCpCreatesNothingWithoutMatches(t *testing.T) {
	base, requested, err := runCp(t, cpWorkflow("my-wf-123", "main", "my-art", "k/result.txt"), nil, "--artifact-name", "no-such-artifact")
	require.NoError(t, err)
	assert.Empty(t, requested)
	_, err = os.Stat(filepath.Join(base, "out"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestArtifactOutputPath(t *testing.T) {
	vars := func(templateName, nodeID string) []cpPathVariable {
		return []cpPathVariable{
			{"templateName", templateName},
			{"namespace", "argo"},
			{"workflowName", "my-wf"},
			{"nodeId", nodeID},
			{"artifactName", "my-art"},
		}
	}
	tests := []struct {
		name, customPath string
		vars             []cpPathVariable
		want             string
	}{
		{"default", "{namespace}/{workflowName}/{nodeId}/outputs/{artifactName}", vars("", "my-wf-123"), filepath.Join("argo", "my-wf", "my-wf-123", "outputs", "my-art")},
		{"absolute path", "/abs/{artifactName}", vars("", "my-wf-123"), filepath.Join("abs", "my-art")},
		{"empty value collapses", "{templateName}/{artifactName}", vars("", "my-wf-123"), "my-art"},
		{"single variable", "{workflowName}", vars("", "my-wf-123"), "my-wf"},
		{"repeated variable", "{artifactName}/{artifactName}", vars("", "my-wf-123"), filepath.Join("my-art", "my-art")},
		// A value containing a placeholder must stay literal, or it could
		// splice in ".." from a later substitution.
		{"value holding a placeholder", "x/{templateName}/{artifactName}", vars("..{nodeId}", ""), filepath.Join("x", "..{nodeId}", "my-art")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := artifactOutputPath(tt.customPath, tt.vars)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCheckPathElement(t *testing.T) {
	for _, value := range []string{"", ".", "..", "a/b", "/a", "a/"} {
		t.Run(value, func(t *testing.T) {
			require.ErrorContains(t, checkPathElement("artifactName", value), "unsafe artifactName")
		})
	}
	backslash := checkPathElement("artifactName", `a\b`)
	if runtime.GOOS == "windows" {
		require.Error(t, backslash)
	} else {
		require.NoError(t, backslash)
	}
	require.NoError(t, checkPathElement("artifactName", "my-art"))
}
