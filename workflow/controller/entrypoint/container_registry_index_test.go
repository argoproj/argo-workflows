package entrypoint

import (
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

func lookup(t *testing.T, registry string) error {
	t.Helper()
	index := &containerRegistryIndex{kubernetesClient: fake.NewSimpleClientset()}
	_, err := index.Lookup(logging.TestContext(t.Context()), registry+"/app", Options{Namespace: "my-ns"})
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

	t.Run("TokenService", func(t *testing.T) {
		err := lookup(t, registry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://localhost:`+port+`/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		})))
		require.EqualError(t, err, "the request to the registry failed")
		assert.False(t, errorsutil.IsTransientErr(logging.TestContext(t.Context()), err))
	})
	t.Run("TokenServiceStatus", func(t *testing.T) {
		err := lookup(t, registry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://localhost:`+port+`/admin"`)
			w.WriteHeader(http.StatusUnauthorized)
		})))
		require.EqualError(t, err, "the request to the registry failed")
		assert.False(t, errorsutil.IsTransientErr(logging.TestContext(t.Context()), err))
	})
	t.Run("Redirect", func(t *testing.T) {
		err := lookup(t, registry(t, http.RedirectHandler(internal.URL+"/admin", http.StatusFound)))
		require.EqualError(t, err, "the request to the registry failed")
		assert.False(t, errorsutil.IsTransientErr(logging.TestContext(t.Context()), err))
	})
	t.Run("ConfigRedirect", func(t *testing.T) {
		// the manifest comes from the registry, and the config blob read after it is redirected, as registries often do to a CDN
		err := lookup(t, registry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/":
			case "/v2/app/manifests/latest":
				w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
				_, _ = fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":2,"digest":"sha256:%064d"},"layers":[]}`, 0)
			default:
				http.Redirect(w, r, internal.URL+"/admin", http.StatusFound)
			}
		})))
		require.EqualError(t, err, "the request to the registry failed")
		assert.False(t, errorsutil.IsTransientErr(logging.TestContext(t.Context()), err))
	})
	t.Run("RegistryStatus", func(t *testing.T) {
		err := lookup(t, registry(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				return
			}
			http.NotFound(w, r)
		})))
		require.EqualError(t, err, "the registry responded with status 404 Not Found")
		assert.False(t, errorsutil.IsTransientErr(logging.TestContext(t.Context()), err))
	})
	t.Run("ConnectionRefused", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		err := lookup(t, closed.Listener.Addr().String())
		require.EqualError(t, err, "the request to the registry failed")
		assert.True(t, errorsutil.IsTransientErr(logging.TestContext(t.Context()), err))
	})
}
