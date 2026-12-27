package client

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/argoproj/argo-workflows/v4/pkg/apiclient"
	infopkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/info"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// useTempTokenStore points the token store at a temporary file and selects a
// test Argo Server, restoring all package state afterwards.
func useTempTokenStore(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "argo", "tokens.json")
	originalPath := tokenStorePath
	originalOpts := ArgoServerOpts
	originalOverrides := overrides
	originalExplicitPath := explicitPath
	originalEnvKubeFlags := envKubeFlags
	originalOffline := Offline
	originalOfflineFiles := OfflineFiles
	tokenStorePath = func() (string, error) { return path, nil }
	ArgoServerOpts = apiclient.ArgoServerOpts{URL: "argo.example.com:443", Path: "/argo/", Secure: true}
	overrides = clientcmd.ConfigOverrides{}
	explicitPath = ""
	envKubeFlags = map[string]string{}
	Offline = false
	OfflineFiles = nil
	t.Cleanup(func() {
		tokenStorePath = originalPath
		ArgoServerOpts = originalOpts
		overrides = originalOverrides
		explicitPath = originalExplicitPath
		envKubeFlags = originalEnvKubeFlags
		Offline = originalOffline
		OfflineFiles = originalOfflineFiles
	})
	return path
}

func writeTestKubeconfig(t *testing.T) string {
	t.Helper()
	kcPath := filepath.Join(t.TempDir(), "kubeconfig")
	content := `apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:6443
users:
- name: default-user
  user:
    token: kube-token` + `
- name: alt-user
  user:
    token: alt-kube-token
contexts:
- name: default
  context:
    cluster: test
    user: default-user
- name: alt
  context:
    cluster: test
    user: alt-user
current-context: default
`
	require.NoError(t, os.WriteFile(kcPath, []byte(content), 0o600))
	return kcPath
}

func unsetArgoToken(t *testing.T) {
	t.Helper()
	t.Setenv("ARGO_TOKEN", "")
	require.NoError(t, os.Unsetenv("ARGO_TOKEN"))
}

func TestTokenStoreRoundTrip(t *testing.T) {
	path := useTempTokenStore(t)
	ctx := logging.TestContext(t.Context())

	stored, err := LoadToken("https://a")
	require.NoError(t, err)
	assert.Nil(t, stored)

	expiry := time.Now().Add(time.Hour).Truncate(time.Second)
	require.NoError(t, SaveToken(ctx, "https://a", StoredToken{Token: "Bearer v2:a", Expiry: expiry}))
	require.NoError(t, SaveToken(ctx, "https://b", StoredToken{Token: "Bearer v2:b"}))

	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(path)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		dirInfo, statErr := os.Stat(filepath.Dir(path))
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	}

	stored, err = LoadToken("https://a")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "Bearer v2:a", stored.Token)
	assert.True(t, expiry.Equal(stored.Expiry))

	deleted, err := DeleteToken(ctx, "https://a")
	require.NoError(t, err)
	assert.True(t, deleted)
	deleted, err = DeleteToken(ctx, "https://a")
	require.NoError(t, err)
	assert.False(t, deleted)

	stored, err = LoadToken("https://b")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "Bearer v2:b", stored.Token)
}

func TestSaveAndDeleteRepairCorruptOrReadOnlyStore(t *testing.T) {
	path := useTempTokenStore(t)
	ctx := logging.TestContext(t.Context())
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))

	_, err := LoadToken("https://a")
	require.ErrorContains(t, err, path)

	// SaveToken repairs a corrupt file and replaces read-only files cleanly.
	require.NoError(t, os.Chmod(path, 0o400))
	require.NoError(t, SaveToken(ctx, "https://a", StoredToken{Token: "Bearer v2:repaired"}))
	stored, err := LoadToken("https://a")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "Bearer v2:repaired", stored.Token)

	// DeleteToken also repairs a corrupt file instead of wedging logout.
	require.NoError(t, os.WriteFile(path, []byte("{corrupt"), 0o600))
	deleted, err := DeleteToken(ctx, "https://a")
	require.NoError(t, err)
	assert.False(t, deleted)
	stored, err = LoadToken("https://a")
	require.NoError(t, err)
	assert.Nil(t, stored)
}

func TestStoredTokenExpired(t *testing.T) {
	now := time.Now()
	assert.False(t, StoredToken{}.Expired(now), "an unknown expiry never expires")
	assert.False(t, StoredToken{Expiry: now.Add(time.Minute)}.Expired(now))
	assert.True(t, StoredToken{Expiry: now}.Expired(now))
}

func TestGetAuthStringPrecedence(t *testing.T) {
	useTempTokenStore(t)
	ctx := logging.TestContext(t.Context())
	unsetArgoToken(t)
	kcPath := writeTestKubeconfig(t)
	t.Setenv("KUBECONFIG", kcPath)
	require.NoError(t, SaveToken(ctx, ServerKey(), StoredToken{Token: "Bearer v2:stored", Expiry: time.Now().Add(time.Hour)}))

	t.Run("saved token beats ambient KUBECONFIG", func(t *testing.T) {
		overrides = clientcmd.ConfigOverrides{}
		explicitPath = ""
		// Namespace flag must not bypass the saved token.
		overrides.Context.Namespace = "team-a"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer v2:stored", authString)
	})

	t.Run("ARGO_TOKEN beats saved token without double Bearer", func(t *testing.T) {
		t.Setenv("ARGO_TOKEN", "Bearer v2:env-token")
		// root.go mirrors ARGO_TOKEN into overrides.AuthInfo.Token when --token is not passed.
		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.Token = "Bearer v2:env-token"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer v2:env-token", authString)
	})

	t.Run("ARGO_TOKEN beats explicit --token", func(t *testing.T) {
		t.Setenv("ARGO_TOKEN", "Bearer v2:env-token")
		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.Token = "explicit-flag"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer v2:env-token", authString)
	})

	t.Run("explicit --token beats saved token", func(t *testing.T) {
		unsetArgoToken(t)
		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.Token = "explicit-flag"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer explicit-flag", authString)
	})

	t.Run("explicit --kubeconfig beats saved token", func(t *testing.T) {
		unsetArgoToken(t)
		overrides = clientcmd.ConfigOverrides{}
		explicitPath = kcPath
		t.Cleanup(func() { explicitPath = "" })
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer kube-token", authString)
	})

	t.Run("explicit --context beats saved token", func(t *testing.T) {
		unsetArgoToken(t)
		overrides = clientcmd.ConfigOverrides{CurrentContext: "alt"}
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer alt-kube-token", authString)
	})

	t.Run("explicit --user beats saved token", func(t *testing.T) {
		unsetArgoToken(t)
		overrides = clientcmd.ConfigOverrides{}
		overrides.Context.AuthInfo = "alt-user"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer alt-kube-token", authString)
	})

	t.Run("explicit --cluster beats saved token", func(t *testing.T) {
		unsetArgoToken(t)
		overrides = clientcmd.ConfigOverrides{}
		overrides.Context.Cluster = "test"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer kube-token", authString)
	})

	t.Run("explicit --username or --password beats saved token", func(t *testing.T) {
		unsetArgoToken(t)
		basicKC := filepath.Join(t.TempDir(), "basic-kubeconfig")
		require.NoError(t, os.WriteFile(basicKC, []byte("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: https://127.0.0.1:6443\nusers:\n- name: basic\n  user: {}\ncontexts:\n- name: default\n  context:\n    cluster: test\n    user: basic\ncurrent-context: default\n"), 0o600))
		t.Setenv("KUBECONFIG", basicKC)

		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.Username = "alice"
		overrides.AuthInfo.Password = "secret"
		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(authString, "Basic "))

		// Either flag alone also bypasses the saved token.
		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.Username = "alice"
		authString, err = GetAuthString(ctx)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(authString, "Basic "))

		basicUserKC := filepath.Join(t.TempDir(), "basic-user-kubeconfig")
		require.NoError(t, os.WriteFile(basicUserKC, []byte("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: https://127.0.0.1:6443\nusers:\n- name: basic\n  user:\n    username: alice\ncontexts:\n- name: default\n  context:\n    cluster: test\n    user: basic\ncurrent-context: default\n"), 0o600))
		t.Setenv("KUBECONFIG", basicUserKC)
		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.Password = "secret"
		authString, err = GetAuthString(ctx)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(authString, "Basic "))
	})

	t.Run("ARGO_TOKEN beats explicit kubeconfig flags without double Bearer", func(t *testing.T) {
		t.Setenv("ARGO_TOKEN", "Bearer v2:env-token")
		for name, setup := range map[string]func(){
			"--kubeconfig": func() { explicitPath = kcPath },
			"--context":    func() { overrides.CurrentContext = "alt" },
			"--user":       func() { overrides.Context.AuthInfo = "alt-user" },
			"--cluster":    func() { overrides.Context.Cluster = "test" },
			"--username":   func() { overrides.AuthInfo.Username = "alice" },
			"--password":   func() { overrides.AuthInfo.Password = "secret" },
		} {
			t.Run(name, func(t *testing.T) {
				overrides = clientcmd.ConfigOverrides{}
				explicitPath = ""
				// root.go mirrors ARGO_TOKEN into overrides.AuthInfo.Token.
				overrides.AuthInfo.Token = "Bearer v2:env-token"
				setup()
				t.Cleanup(func() { explicitPath = "" })

				authString, err := GetAuthString(ctx)
				require.NoError(t, err)
				assert.Equal(t, "Bearer v2:env-token", authString)
			})
		}
	})
}

func TestGetAuthStringExpiredStoredTokenErrors(t *testing.T) {
	useTempTokenStore(t)
	ctx := logging.TestContext(t.Context())
	unsetArgoToken(t)
	t.Setenv("KUBECONFIG", writeTestKubeconfig(t))
	require.NoError(t, SaveToken(ctx, ServerKey(), StoredToken{Token: "Bearer v2:expired", Expiry: time.Now().Add(-time.Minute)}))

	_, err := GetAuthString(ctx)
	require.ErrorContains(t, err, "expired")
	require.ErrorContains(t, err, "argo auth login")
}

func TestGetAuthStringIgnoresStoredTokenWithoutArgoServer(t *testing.T) {
	useTempTokenStore(t)
	ctx := logging.TestContext(t.Context())
	unsetArgoToken(t)
	t.Setenv("KUBECONFIG", writeTestKubeconfig(t))
	require.NoError(t, SaveToken(ctx, ServerKey(), StoredToken{Token: "Bearer v2:stored"}))
	ArgoServerOpts.URL = ""

	authString, err := GetAuthString(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Bearer kube-token", authString)
}

func TestGetAuthStringWarnsAndFallsThroughWhenStoreUnreadable(t *testing.T) {
	path := useTempTokenStore(t)
	unsetArgoToken(t)
	t.Setenv("KUBECONFIG", writeTestKubeconfig(t))

	t.Run("corrupt tokens.json", func(t *testing.T) {
		hook := logging.NewTestHook()
		ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Warn, logging.Text, hook))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))

		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer kube-token", authString)
		assert.NotEmpty(t, hook.AllEntries())
	})

	t.Run("missing HOME and XDG_CONFIG_HOME", func(t *testing.T) {
		hook := logging.NewTestHook()
		ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Warn, logging.Text, hook))
		tokenStorePath = func() (string, error) { return "", errors.New("neither $XDG_CONFIG_HOME nor $HOME are defined") }

		authString, err := GetAuthString(ctx)
		require.NoError(t, err)
		assert.Equal(t, "Bearer kube-token", authString)
		assert.NotEmpty(t, hook.AllEntries())
	})
}

type unauthenticatedGRPCServer struct {
	infopkg.UnimplementedInfoServiceServer
	workflowpkg.UnimplementedWorkflowServiceServer
}

func (unauthenticatedGRPCServer) GetUserInfo(context.Context, *infopkg.GetUserInfoRequest) (*infopkg.GetUserInfoResponse, error) {
	return nil, status.Error(codes.Unauthenticated, "failed to decrypt token")
}

func (unauthenticatedGRPCServer) WatchWorkflows(*workflowpkg.WatchWorkflowsRequest, workflowpkg.WorkflowService_WatchWorkflowsServer) error {
	return status.Error(codes.Unauthenticated, "failed to decrypt token")
}

func TestNewAPIClientHintsOnRejectedSavedToken(t *testing.T) {
	t.Run("HTTP1", func(t *testing.T) {
		useTempTokenStore(t)
		unsetArgoToken(t)
		t.Setenv("KUBECONFIG", writeTestKubeconfig(t))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": int(codes.Unauthenticated), "message": "failed to decrypt token"})
		}))
		t.Cleanup(srv.Close)

		ArgoServerOpts.URL = strings.TrimPrefix(srv.URL, "http://")
		ArgoServerOpts.Path = ""
		ArgoServerOpts.Secure = false
		ArgoServerOpts.HTTP1 = true

		ctx := logging.TestContext(t.Context())
		require.NoError(t, SaveToken(ctx, ServerKey(), StoredToken{Token: "Bearer v2:revoked"}))

		rpcCtx, apiClient, err := NewAPIClient(ctx)
		require.NoError(t, err)
		infoClient, err := apiClient.NewInfoServiceClient()
		require.NoError(t, err)
		_, err = infoClient.GetUserInfo(rpcCtx, &infopkg.GetUserInfoRequest{})
		err = WithSavedTokenHint(err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.ErrorContains(t, err, "argo auth login")

		// Non-gRPC 401 errors (such as argo cp) also receive the hint.
		err = WithSavedTokenHint(&HTTPStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"})
		require.ErrorContains(t, err, "argo auth login")

		// Explicit --token should not claim a saved login token failed.
		overrides.AuthInfo.Token = "explicit"
		rpcCtx, apiClient, err = NewAPIClient(ctx)
		require.NoError(t, err)
		infoClient, err = apiClient.NewInfoServiceClient()
		require.NoError(t, err)
		_, err = infoClient.GetUserInfo(rpcCtx, &infopkg.GetUserInfoRequest{})
		err = WithSavedTokenHint(err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		assert.NotContains(t, err.Error(), "argo auth login")
	})

	t.Run("gRPC unary and stream", func(t *testing.T) {
		useTempTokenStore(t)
		unsetArgoToken(t)
		lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		grpcSrv := grpc.NewServer()
		svc := unauthenticatedGRPCServer{}
		infopkg.RegisterInfoServiceServer(grpcSrv, svc)
		workflowpkg.RegisterWorkflowServiceServer(grpcSrv, svc)
		go func() { _ = grpcSrv.Serve(lis) }()
		t.Cleanup(grpcSrv.Stop)

		ArgoServerOpts.URL = lis.Addr().String()
		ArgoServerOpts.Path = ""
		ArgoServerOpts.Secure = false
		ArgoServerOpts.HTTP1 = false

		ctx := logging.TestContext(t.Context())
		require.NoError(t, SaveToken(ctx, ServerKey(), StoredToken{Token: "Bearer v2:revoked"}))

		rpcCtx, apiClient, err := NewAPIClient(ctx)
		require.NoError(t, err)
		infoClient, err := apiClient.NewInfoServiceClient()
		require.NoError(t, err)
		_, err = infoClient.GetUserInfo(rpcCtx, &infopkg.GetUserInfoRequest{})
		err = WithSavedTokenHint(err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.ErrorContains(t, err, "argo auth login")

		stream, err := apiClient.NewWorkflowServiceClient(rpcCtx).WatchWorkflows(rpcCtx, &workflowpkg.WatchWorkflowsRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		err = WithSavedTokenHint(err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
		require.ErrorContains(t, err, "argo auth login")
	})
}

func TestNewHTTPClientSharesTLSAndProxyConfig(t *testing.T) {
	useTempTokenStore(t)

	t.Run("requires paired client certificate and key", func(t *testing.T) {
		overrides = clientcmd.ConfigOverrides{}
		overrides.AuthInfo.ClientCertificate = "/nonexistent.crt"
		_, _, err := NewHTTPClient(nil)
		require.ErrorContains(t, err, "--client-certificate and --client-key")
	})

	t.Run("uses explicit proxy URL", func(t *testing.T) {
		overrides = clientcmd.ConfigOverrides{}
		var proxied bool
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxied = true
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(proxySrv.Close)
		overrides.ClusterInfo.ProxyURL = proxySrv.URL

		httpClient, _, err := NewHTTPClient(nil)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://argo.example.com/oauth2/redirect", nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.True(t, proxied)
	})
}

func TestSaveAndDeleteTokenConcurrent(t *testing.T) {
	useTempTokenStore(t)
	ctx := logging.TestContext(t.Context())
	// few enough that each gets the lock before tokenStoreLockTimeout, also on slow Windows runners
	const workers = 4
	var wg sync.WaitGroup
	for i := range workers {
		server := "https://server-" + string(rune('a'+i))
		require.NoError(t, SaveToken(ctx, server+"-del", StoredToken{Token: "Bearer v2:del"}))
	}
	for i := range workers {
		server := "https://server-" + string(rune('a'+i))
		wg.Go(func() {
			assert.NoError(t, SaveToken(ctx, server, StoredToken{Token: "Bearer v2:" + server}))
		})
		wg.Go(func() {
			_, err := DeleteToken(ctx, server+"-del")
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	for i := range workers {
		server := "https://server-" + string(rune('a'+i))
		stored, err := LoadToken(server)
		require.NoError(t, err)
		require.NotNil(t, stored, "concurrent SaveToken lost %s", server)
		assert.Equal(t, "Bearer v2:"+server, stored.Token)
		deleted, err := LoadToken(server + "-del")
		require.NoError(t, err)
		assert.Nil(t, deleted, "concurrent DeleteToken lost deletion of %s-del", server)
	}
}
