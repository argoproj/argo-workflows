package commands

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-workflows/v4/cmd/argo/commands/client"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func saveClientState(t *testing.T) {
	t.Helper()
	origOpts := client.ArgoServerOpts
	origOffline := client.Offline
	origOfflineFiles := client.OfflineFiles
	t.Cleanup(func() {
		client.ArgoServerOpts = origOpts
		client.Offline = origOffline
		client.OfflineFiles = origOfflineFiles
		client.AddKubectlFlagsToCmd(&cobra.Command{})
	})
}

func useTempConfigHome(t *testing.T) {
	t.Helper()
	cfgHome := t.TempDir()
	t.Setenv("HOME", cfgHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("AppData", cfgHome)
}

func writeRootTestKubeconfig(t *testing.T) string {
	t.Helper()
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
- name: alt-user
  user:
    token: alt-kube-token
contexts:
- name: c
  context:
    cluster: c
    user: u
current-context: c
`), 0o600))
	return kcPath
}

func runRootToken(t *testing.T, args ...string) (string, error) {
	t.Helper()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() { os.Stdout = oldStdout }()

	cmd := NewCommand()
	require.NoError(t, cmd.PersistentFlags().Parse(args))
	tokenCmd, _, err := cmd.Find([]string{"auth", "token"})
	require.NoError(t, err)
	tokenCmd.SetContext(logging.TestContext(t.Context()))
	tokenCmd.SetErr(io.Discard)
	execErr := tokenCmd.RunE(tokenCmd, nil)
	_ = w.Close()
	out, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	return string(out), execErr
}

func TestRootCommandArgoTokenWithContextDoesNotDoubleBearer(t *testing.T) {
	saveClientState(t)
	kcPath := writeRootTestKubeconfig(t)

	t.Setenv("KUBECONFIG", kcPath)
	t.Setenv("ARGO_TOKEN", "Bearer v2:x")

	out, err := runRootToken(t, "--context", "c")
	require.NoError(t, err)
	assert.Equal(t, "Bearer v2:x\n", out)
}

func TestRootCommandEnvKubeFlagsDoNotBypassSavedToken(t *testing.T) {
	saveClientState(t)
	useTempConfigHome(t)
	t.Setenv("ARGO_TOKEN", "")
	require.NoError(t, os.Unsetenv("ARGO_TOKEN"))
	t.Setenv("KUBECONFIG", writeRootTestKubeconfig(t))
	t.Setenv("ARGO_SERVER", "argo.example.com:443")
	t.Setenv("ARGO_SECURE", "true")

	client.ArgoServerOpts.URL = "argo.example.com:443"
	client.ArgoServerOpts.Secure = true
	client.ArgoServerOpts.Path = ""
	require.NoError(t, client.SaveToken(logging.TestContext(t.Context()), client.ServerKey(), client.StoredToken{Token: "Bearer v2:saved"}))

	t.Run("env forms do not bypass saved token", func(t *testing.T) {
		t.Setenv("ARGO_USER", "alan")
		t.Setenv("ARGO_CONTEXT", "nonexistent-context")

		out, err := runRootToken(t)
		require.NoError(t, err)
		assert.Equal(t, "Bearer v2:saved\n", out)
	})

	t.Run("explicit CLI --user bypasses saved token", func(t *testing.T) {
		out, err := runRootToken(t, "--user", "alt-user", "--server", "https://127.0.0.1:6443")
		require.NoError(t, err)
		assert.Equal(t, "Bearer alt-kube-token\n", out)
	})
}

func TestRootCommandHintsWhenSavedTokenRejected(t *testing.T) {
	saveClientState(t)
	useTempConfigHome(t)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent"))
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

type unauthenticatedWatchServer struct {
	workflowpkg.UnimplementedWorkflowServiceServer
}

func (unauthenticatedWatchServer) WatchWorkflows(*workflowpkg.WatchWorkflowsRequest, workflowpkg.WorkflowService_WatchWorkflowsServer) error {
	return status.Error(codes.Unauthenticated, "failed to decrypt token")
}

func TestRootCommandHintsOnWatchAndWaitWhenSavedTokenRejected(t *testing.T) {
	saveClientState(t)
	useTempConfigHome(t)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent"))
	t.Setenv("ARGO_TOKEN", "")
	require.NoError(t, os.Unsetenv("ARGO_TOKEN"))

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer()
	workflowpkg.RegisterWorkflowServiceServer(grpcSrv, unauthenticatedWatchServer{})
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(grpcSrv.Stop)

	t.Setenv("ARGO_SERVER", lis.Addr().String())
	t.Setenv("ARGO_SECURE", "false")
	t.Setenv("ARGO_HTTP1", "false")
	t.Setenv("ARGO_NAMESPACE", "argo")

	client.Offline = false
	client.OfflineFiles = nil
	client.ArgoServerOpts.URL = lis.Addr().String()
	client.ArgoServerOpts.Secure = false
	client.ArgoServerOpts.Path = ""
	require.NoError(t, client.SaveToken(logging.TestContext(t.Context()), client.ServerKey(), client.StoredToken{Token: "Bearer v2:revoked"}))

	for _, args := range [][]string{{"watch", "my-wf"}, {"wait", "my-wf"}} {
		t.Run(args[0], func(t *testing.T) {
			cmd := NewCommand()
			subCmd, subArgs, findErr := cmd.Find(args)
			require.NoError(t, findErr)
			require.NoError(t, subCmd.ParseFlags(subArgs))
			subCmd.SetContext(context.WithoutCancel(logging.TestContext(t.Context())))
			subCmd.SetOut(io.Discard)
			subCmd.SetErr(io.Discard)
			runErr := subCmd.RunE(subCmd, subArgs)
			require.ErrorContains(t, runErr, "argo auth login")
		})
	}
}
