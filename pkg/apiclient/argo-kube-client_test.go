package apiclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"

	workflow "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// listKinds are the list kinds of the resources the caches list.
var listKinds = map[string]string{
	"workflows":                "WorkflowList",
	"workflowtemplates":        "WorkflowTemplateList",
	"clusterworkflowtemplates": "ClusterWorkflowTemplateList",
}

// fakeAPIServer allows every access review and serves empty lists, so the caches sync.
type fakeAPIServer struct {
	// neverSync is a resource whose list always fails.
	neverSync string
	// failReviews makes every access review error.
	failReviews bool

	restConfig *restclient.Config
	// listed is closed on the first request for neverSync.
	listed  chan struct{}
	stopped chan struct{}
	mu      sync.Mutex
	watches map[string]int
}

func (f *fakeAPIServer) start(t *testing.T) *fakeAPIServer {
	t.Helper()
	f.listed, f.stopped, f.watches = make(chan struct{}), make(chan struct{}), map[string]int{}
	closeListed := sync.OnceFunc(func() { close(f.listed) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resource := path.Base(r.URL.Path)
		listKind, ok := listKinds[resource]
		switch {
		case resource == "selfsubjectaccessreviews" && !f.failReviews:
			_, _ = io.WriteString(w, `{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","status":{"allowed":true}}`)
		case !ok || resource == f.neverSync:
			if resource == f.neverSync {
				closeListed()
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Query().Get("sendInitialEvents") == "true":
			// no streaming lists: the reflector falls back to a list
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Query().Get("watch") != "":
			// a watch with no events, open until the client or the test is done
			f.addWatch(resource, 1)
			defer f.addWatch(resource, -1)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-f.stopped:
			}
		default:
			_, _ = fmt.Fprintf(w, `{"apiVersion":"argoproj.io/v1alpha1","kind":%q,"metadata":{"resourceVersion":"1"},"items":[]}`, listKind)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(f.stopped) }) // runs first, so srv.Close does not wait on watches
	f.restConfig = &restclient.Config{Host: srv.URL}
	return f
}

func (f *fakeAPIServer) addWatch(resource string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watches[resource] += n
}

// watched is how many of the resources have an open watch, which is how many of the
// caches are running.
func (f *fakeAPIServer) watched() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, watches := range f.watches {
		if watches > 0 {
			n++
		}
	}
	return n
}

func newTestArgoKubeClient(t *testing.T, opts ArgoKubeOpts, restConfig *restclient.Config) *argoKubeClient {
	t.Helper()
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err)
	wfClient, err := workflow.NewForConfig(restConfig)
	require.NoError(t, err)
	return &argoKubeClient{opts: opts, instanceIDService: instanceid.NewService(""), namespace: "argo", kubeClient: kubeClient, wfClient: wfClient}
}

func TestStartStores(t *testing.T) {
	allCaches := func(closeCh chan struct{}) ArgoKubeOpts {
		return ArgoKubeOpts{CachingCloseCh: closeCh, CacheWorkflows: true, CacheWorkflowTemplates: true, CacheClusterWorkflowTemplates: true}
	}
	// requireStopped checks that a failed start left nothing behind.
	requireStopped := func(t *testing.T, api *fakeAPIServer, a *argoKubeClient) {
		t.Helper()
		<-a.cacheCtx.Done()
		assert.Nil(t, a.wfStore, "nothing can close the SQLite store of a client that was not made")
		require.Eventually(t, func() bool { return api.watched() == 0 }, 10*time.Second, 10*time.Millisecond)
	}
	for _, resource := range []string{"workflowtemplates", "clusterworkflowtemplates"} {
		t.Run("CtxDoneWhileSyncing/"+resource, func(t *testing.T) {
			api := (&fakeAPIServer{neverSync: resource}).start(t)
			a := newTestArgoKubeClient(t, allCaches(nil), api.restConfig)
			ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
			go func() {
				<-api.listed
				cancel()
			}()
			require.ErrorIs(t, a.startStores(ctx, api.restConfig), context.Canceled)
			requireStopped(t, api, a)
		})
		t.Run("CachingCloseChClosedWhileSyncing/"+resource, func(t *testing.T) {
			api := (&fakeAPIServer{neverSync: resource}).start(t)
			closeCh := make(chan struct{})
			a := newTestArgoKubeClient(t, allCaches(closeCh), api.restConfig)
			go func() {
				<-api.listed
				close(closeCh)
			}()
			require.ErrorContains(t, a.startStores(logging.TestContext(t.Context()), api.restConfig), "CachingCloseCh was closed")
			requireStopped(t, api, a)
		})
	}
	t.Run("CtxDoneBeforeStart", func(t *testing.T) {
		api := (&fakeAPIServer{}).start(t)
		a := newTestArgoKubeClient(t, ArgoKubeOpts{}, api.restConfig)
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		cancel()
		require.ErrorIs(t, a.startStores(ctx, api.restConfig), context.Canceled)
	})
	t.Run("AccessReviewErrors", func(t *testing.T) {
		api := (&fakeAPIServer{failReviews: true}).start(t)
		a := newTestArgoKubeClient(t, allCaches(nil), api.restConfig)
		err := a.startStores(logging.TestContext(t.Context()), api.restConfig)
		require.True(t, apierrors.IsServiceUnavailable(err), "got %v", err)
		requireStopped(t, api, a)
	})
	t.Run("CachesOutliveCtxUntilCachingCloseChCloses", func(t *testing.T) {
		api := (&fakeAPIServer{}).start(t)
		closeCh := make(chan struct{})
		a := newTestArgoKubeClient(t, allCaches(closeCh), api.restConfig)
		ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
		defer cancel()
		require.NoError(t, a.startStores(ctx, api.restConfig))
		a.NewWorkflowServiceClient(ctx) // starts the workflow cache
		require.Eventually(t, func() bool { return api.watched() == len(listKinds) }, 10*time.Second, 10*time.Millisecond)
		cancel()
		assert.Never(t, func() bool { return api.watched() != len(listKinds) }, 200*time.Millisecond, 10*time.Millisecond)
		close(closeCh)
		require.Eventually(t, func() bool { return api.watched() == 0 }, 10*time.Second, 10*time.Millisecond)
	})
}
