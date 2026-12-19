package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestRootCommandArgoTokenWithContextDoesNotDoubleBearer(t *testing.T) {
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kcPath, []byte(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://127.0.0.1:6443
users:
- name: u
  user:
    token: kube-token
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
`), 0o600))

	t.Setenv("KUBECONFIG", kcPath)
	t.Setenv("ARGO_TOKEN", "Bearer v2:x")

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	cmd := NewCommand()
	cmd.SetArgs([]string{"auth", "token", "--context", "c"})
	cmd.SetErr(io.Discard)
	err = cmd.Execute()
	_ = w.Close()
	out, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	require.NoError(t, err)
	assert.Equal(t, "Bearer v2:x\n", string(out))
}

func TestRootCommandHintsWhenSavedTokenRejected(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("HOME", cfgHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("AppData", cfgHome)
	t.Setenv("ARGO_TOKEN", "")
	require.NoError(t, os.Unsetenv("ARGO_TOKEN"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": int(codes.Unauthenticated), "message": "failed to decrypt token"})
	}))
	t.Cleanup(srv.Close)

	t.Setenv("ARGO_SERVER", strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("ARGO_SECURE", "false")
	t.Setenv("ARGO_HTTP1", "true")
	t.Setenv("ARGO_NAMESPACE", "argo")

	client.Offline = false
	client.OfflineFiles = nil
	client.ArgoServerOpts.URL = strings.TrimPrefix(srv.URL, "http://")
	client.ArgoServerOpts.Secure = false
	client.ArgoServerOpts.Path = ""
	require.NoError(t, client.SaveToken(logging.TestContext(t.Context()), client.ServerKey(), client.StoredToken{Token: "Bearer v2:revoked"}))

	cmd := NewCommand()
	listCmd, _, err := cmd.Find([]string{"list"})
	require.NoError(t, err)
	listCmd.SetContext(logging.TestContext(t.Context()))
	listCmd.SetOut(io.Discard)
	listCmd.SetErr(io.Discard)
	err = listCmd.RunE(listCmd, nil)
	require.ErrorContains(t, err, "argo auth login")
}
