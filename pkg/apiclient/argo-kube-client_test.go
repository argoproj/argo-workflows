package apiclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"

	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// templateListKinds are the list kinds of the template resources the caches list.
var templateListKinds = map[string]string{
	"workflowtemplates":        "WorkflowTemplateList",
	"clusterworkflowtemplates": "ClusterWorkflowTemplateList",
}

// fakeAPIServer allows every access review and serves empty template lists, so the
// caches sync, except for the neverSync resource, whose list always fails. listed is
// closed on the first request for neverSync.
func fakeAPIServer(t *testing.T, neverSync string) (*restclient.Config, <-chan struct{}) {
	t.Helper()
	listed := make(chan struct{})
	closeListed := sync.OnceFunc(func() { close(listed) })
	stopped := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/selfsubjectaccessreviews") {
			_, _ = io.WriteString(w, `{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`)
			return
		}
		resource := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		listKind, ok := templateListKinds[resource]
		switch {
		case !ok || resource == neverSync:
			if resource == neverSync {
				closeListed()
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Query().Get("sendInitialEvents") == "true":
			// no streaming lists: the reflector falls back to a list
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Query().Get("watch") != "":
			// a watch with no events, open until the client or the test is done
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-stopped:
			}
		default:
			_, _ = fmt.Fprintf(w, `{"apiVersion":"argoproj.io/v1alpha1","kind":%q,"metadata":{"resourceVersion":"1"},"items":[]}`, listKind)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stopped) }) // runs first, so srv.Close does not wait on watches
	return &restclient.Config{Host: srv.URL}, listed
}

func newTestArgoKubeClient(t *testing.T, opts ArgoKubeOpts, restConfig *restclient.Config) *argoKubeClient {
	t.Helper()
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)
	return &argoKubeClient{opts: opts, instanceIDService: instanceid.NewService(""), namespace: "argo", kubeClient: kubeClient}
}

func TestStartStores(t *testing.T) {
	allCaches := ArgoKubeOpts{CacheWorkflowTemplates: true, CacheClusterWorkflowTemplates: true}
	for _, resource := range []string{"workflowtemplates", "clusterworkflowtemplates"} {
		t.Run("CtxDoneWhileSyncing/"+resource, func(t *testing.T) {
			restConfig, listed := fakeAPIServer(t, resource)
			a := newTestArgoKubeClient(t, allCaches, restConfig)
			ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
			go func() {
				<-listed
				cancel()
			}()
			require.ErrorIs(t, a.startStores(ctx, restConfig), context.Canceled)
			<-a.cacheCtx.Done()
		})
	}
	t.Run("CtxDoneBeforeStart", func(t *testing.T) {
		restConfig, _ := fakeAPIServer(t, "")
		a := newTestArgoKubeClient(t, ArgoKubeOpts{}, restConfig)
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		cancel()
		require.ErrorIs(t, a.startStores(ctx, restConfig), context.Canceled)
	})
	t.Run("CachesOutliveCtx", func(t *testing.T) {
		restConfig, _ := fakeAPIServer(t, "")
		closeCh := make(chan struct{})
		defer close(closeCh)
		a := newTestArgoKubeClient(t, ArgoKubeOpts{CachingCloseCh: closeCh, CacheWorkflowTemplates: true, CacheClusterWorkflowTemplates: true}, restConfig)
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		require.NoError(t, a.startStores(ctx, restConfig))
		cancel()
		assert.Never(t, func() bool { return a.cacheCtx.Err() != nil }, 100*time.Millisecond, 10*time.Millisecond)
	})
	t.Run("ClosingCachingCloseChStopsTheCaches", func(t *testing.T) {
		restConfig, _ := fakeAPIServer(t, "")
		closeCh := make(chan struct{})
		a := newTestArgoKubeClient(t, ArgoKubeOpts{CachingCloseCh: closeCh, CacheWorkflowTemplates: true, CacheClusterWorkflowTemplates: true}, restConfig)
		require.NoError(t, a.startStores(logging.TestContext(t.Context()), restConfig))
		require.NoError(t, a.cacheCtx.Err())
		close(closeCh)
		<-a.cacheCtx.Done()
	})
}
