package apiclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"

	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestCachingContext(t *testing.T) {
	t.Run("OutlivesCtx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cacheCtx := cachingContext(ctx, nil)
		cancel()
		assert.NoError(t, cacheCtx.Err())
	})
	t.Run("DoneOnceCloseChCloses", func(t *testing.T) {
		closeCh := make(chan struct{})
		cacheCtx := cachingContext(t.Context(), closeCh)
		require.NoError(t, cacheCtx.Err())
		close(closeCh)
		<-cacheCtx.Done()
	})
}

// fakeAPIServer allows every access review and never lets a ClusterWorkflowTemplate
// list succeed, so that cache never syncs. listed is closed on the first list.
func fakeAPIServer(t *testing.T) (*restclient.Config, <-chan struct{}) {
	t.Helper()
	listed := make(chan struct{})
	closeListed := sync.OnceFunc(func() { close(listed) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/clusterworkflowtemplates") {
			closeListed()
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	return &restclient.Config{Host: srv.URL}, listed
}

func newTestArgoKubeClient(t *testing.T, opts ArgoKubeOpts, restConfig *restclient.Config) *argoKubeClient {
	t.Helper()
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)
	return &argoKubeClient{opts: opts, instanceIDService: instanceid.NewService(""), namespace: "argo", kubeClient: kubeClient}
}

func TestStartStores(t *testing.T) {
	t.Run("CtxDoneWhileSyncingStopsTheCaches", func(t *testing.T) {
		restConfig, listed := fakeAPIServer(t)
		a := newTestArgoKubeClient(t, ArgoKubeOpts{CacheClusterWorkflowTemplates: true}, restConfig)
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		go func() {
			<-listed
			cancel()
		}()
		require.ErrorIs(t, a.startStores(ctx, restConfig), context.Canceled)
		<-a.cacheCtx.Done()
	})
	t.Run("CachesOutliveCtx", func(t *testing.T) {
		restConfig, _ := fakeAPIServer(t)
		a := newTestArgoKubeClient(t, ArgoKubeOpts{}, restConfig)
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		require.NoError(t, a.startStores(ctx, restConfig))
		cancel()
		assert.NoError(t, a.cacheCtx.Err())
	})
}
