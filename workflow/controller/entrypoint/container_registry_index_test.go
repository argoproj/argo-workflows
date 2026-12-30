package entrypoint

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// registry serves the handler as a registry, and returns its host
func registry(t *testing.T, handler http.Handler) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

const fallbackMessage = "could not read the image's command from the registry"

func lookup(ctx context.Context, t *testing.T, registry string) error {
	t.Helper()
	index := &containerRegistryIndex{kubernetesClient: fake.NewSimpleClientset()}
	_, err := index.Lookup(ctx, registry+"/app", Options{Namespace: "my-ns"})
	return err
}

func TestContainerRegistryIndex_LookupError(t *testing.T) {
	// stands for a service the controller can reach and a workflow's pods cannot
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = w.Write([]byte(`{"internal":"response"}`))
			return
		}
		http.Error(w, `{"internal":"response"}`, http.StatusForbidden)
	}))
	defer internal.Close()
	_, port, err := net.SplitHostPort(internal.Listener.Addr().String())
	require.NoError(t, err)

	tokenService := func(path string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://localhost:`+port+path+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}

	tests := []struct {
		name      string
		handler   http.HandlerFunc
		message   string
		transient bool
		logged    string // what the full error in the log has, and the returned error leaves out
	}{
		{"TokenService", tokenService("/token"), fallbackMessage, false, `{"internal":"response"}`},
		{"TokenServiceStatus", tokenService("/admin"), fallbackMessage, false, `{"internal":"response"}`},
		{"Redirect", http.RedirectHandler(internal.URL+"/admin", http.StatusFound).ServeHTTP, fallbackMessage, false, `{"internal":"response"}`},
		{"ConfigRedirect", func(w http.ResponseWriter, r *http.Request) {
			// the manifest comes from the registry, and the config blob read after it is redirected, as registries often do to a CDN
			switch r.URL.Path {
			case "/v2/":
			case "/v2/app/manifests/latest":
				w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
				_, _ = fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":2,"digest":"sha256:%064d"},"layers":[]}`, 0)
			default:
				http.Redirect(w, r, internal.URL+"/admin", http.StatusFound)
			}
		}, fallbackMessage, false, `{"internal":"response"}`},
		{"RegistryStatus", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				return
			}
			http.NotFound(w, r)
		}, "the registry responded with status 404 Not Found", false, "404"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := logging.NewTestHook()
			ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.Text, hook))
			err := lookup(ctx, t, registry(t, tt.handler))
			require.EqualError(t, err, tt.message)
			assert.Equal(t, tt.transient, errorsutil.IsTransientErr(ctx, err))
			assertFullErrorLogged(t, hook, tt.logged)
		})
	}
	t.Run("ConnectionRefused", func(t *testing.T) {
		hook := logging.NewTestHook()
		ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Info, logging.Text, hook))
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		err := lookup(ctx, t, closed.Listener.Addr().String())
		require.EqualError(t, err, fallbackMessage)
		assert.True(t, errorsutil.IsTransientErr(ctx, err))
		assertFullErrorLogged(t, hook, "connection refused")
	})
}

// assertFullErrorLogged checks that the controller log has the error the registry client returned, which the error returned to the caller leaves out
func assertFullErrorLogged(t *testing.T, hook *logging.TestHook, logged string) {
	t.Helper()
	var found bool
	for _, e := range hook.AllEntries() {
		if e.Level == logging.Warn && e.Msg == "failed to look up the image's entrypoint in its registry" {
			found = true
			assert.Contains(t, fmt.Sprint(e.Fields["error"]), logged)
		}
	}
	assert.True(t, found, "expected a warning with the full error")
}
