package apiserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeinformers "k8s.io/client-go/informers"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	eventpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/event"
	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewf "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	"github.com/argoproj/argo-workflows/v4/server/auth"
	"github.com/argoproj/argo-workflows/v4/server/event"
	"github.com/argoproj/argo-workflows/v4/util/instanceid"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// startServer serves handler on a random local port. The returned channel is
// closed once Serve has returned and checkServeErr has accepted its error
// (checkServeErr calls os.Exit for any error that isn't a graceful shutdown).
func startServer(t *testing.T, handler http.Handler) (*http.Server, string, <-chan struct{}) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	conn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: handler}
	served := make(chan struct{})
	go func() {
		(&argoServer{}).checkServeErr(ctx, "httpServer", srv.Serve(conn))
		close(served)
	}()
	return srv, "http://" + conn.Addr().String(), served
}

func getWithContext(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

func TestShutdownHTTPServer(t *testing.T) {
	t.Run("InFlightRequestFinishes", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		srv, url, served := startServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			_, _ = io.WriteString(w, "done")
		}))

		type result struct {
			body string
			err  error
		}
		resp := make(chan result, 1)
		go func() {
			r, err := getWithContext(t.Context(), url)
			if err != nil {
				resp <- result{err: err}
				return
			}
			defer r.Body.Close()
			b, err := io.ReadAll(r.Body)
			resp <- result{string(b), err}
		}()
		<-started

		ctx := logging.TestContext(t.Context())
		shutdownDone := make(chan struct{})
		go func() {
			shutdownHTTPServer(ctx, srv, 10*time.Second)
			close(shutdownDone)
		}()
		<-served // Serve returns as soon as shutdown starts, and the process survived checkServeErr

		r0, err := getWithContext(t.Context(), url)
		if err == nil {
			r0.Body.Close()
		}
		require.Error(t, err, "new connections should be refused once shutdown starts")

		close(release)
		r := <-resp
		require.NoError(t, r.err)
		assert.Equal(t, "done", r.body)
		<-shutdownDone
	})

	t.Run("StuckRequestIsClosedAfterTimeout", func(t *testing.T) {
		started := make(chan struct{})
		srv, url, served := startServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done() // a watch stream that never ends on its own
		}))
		go func() {
			if r, err := getWithContext(t.Context(), url); err == nil {
				r.Body.Close()
			}
		}()
		<-started

		start := time.Now()
		shutdownHTTPServer(logging.TestContext(t.Context()), srv, 100*time.Millisecond)
		assert.Less(t, time.Since(start), 5*time.Second)
		<-served
	})
}

// An HTTP API request that the server accepted before shutdown, but whose gateway
// call to the gRPC server only starts after the server stopped accepting
// connections, still succeeds: the gateway doesn't reach the gRPC server through
// the server's own port.
func TestShutdownDrainsGatewayRequests(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	gatewayListener := bufconn.Listen(gatewayListenerBufferSize)
	grpcServer := grpc.NewServer()
	workflowpkg.RegisterWorkflowServiceServer(grpcServer, &fakeWorkflowServer{})
	go func() { _ = grpcServer.Serve(gatewayListener) }()
	gwmux := newGatewayMux()
	require.NoError(t, workflowpkg.RegisterWorkflowServiceHandlerFromEndpoint(ctx, gwmux, gatewayEndpoint, gatewayDialOptions(gatewayListener, 1024*1024)))

	accepted, release := make(chan struct{}), make(chan struct{})
	srv, url, served := startServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(accepted)
		<-release
		gwmux.ServeHTTP(w, r)
	}))

	type result struct {
		status int
		body   string
		err    error
	}
	resp := make(chan result, 1)
	go func() {
		r, err := getWithContext(t.Context(), url+"/api/v1/workflows/argo/my-wf")
		if err != nil {
			resp <- result{err: err}
			return
		}
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		resp <- result{r.StatusCode, string(b), err}
	}()
	<-accepted

	shutdownDone := make(chan struct{})
	go func() {
		shutdownHTTPServer(ctx, srv, 10*time.Second)
		close(shutdownDone)
	}()
	<-served // the server no longer accepts connections

	close(release)
	r := <-resp
	require.NoError(t, r.err)
	assert.Equal(t, http.StatusOK, r.status, r.body)
	assert.Contains(t, r.body, `"name":"my-wf"`)
	<-shutdownDone

	start := time.Now()
	stopGRPCServer(ctx, grpcServer, 5*time.Second)
	assert.Less(t, time.Since(start), 5*time.Second, "no gateway calls should be left")
}

// A shutdown signal that arrives just as the server starts can stop the gRPC server
// before the gateway's Serve call starts. That Serve returns grpc.ErrServerStopped,
// which checkServeErr must treat as a graceful shutdown rather than exit the process.
func TestCheckServeErrGRPCStoppedBeforeServe(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	grpcServer := grpc.NewServer()
	stopGRPCServer(ctx, grpcServer, 5*time.Second)
	err := grpcServer.Serve(bufconn.Listen(gatewayListenerBufferSize))
	require.ErrorIs(t, err, grpc.ErrServerStopped)
	(&argoServer{}).checkServeErr(ctx, "grpcGateway", err) // the test process survives
}

func TestNewServeContext(t *testing.T) {
	t.Run("SignalBeforeStartedAbortsStartup", func(t *testing.T) {
		ctx, signal := context.WithCancel(logging.TestContext(t.Context()))
		serveCtx, started, stop := newServeContext(ctx)
		defer stop()
		signal()
		assert.False(t, started())
		require.ErrorIs(t, serveCtx.Err(), context.Canceled, "serveCtx is done once started returns false")
		assert.False(t, started(), "started keeps its answer")
	})
	t.Run("SignalAfterStartedLeavesServing", func(t *testing.T) {
		ctx, signal := context.WithCancel(logging.TestContext(t.Context()))
		serveCtx, started, stop := newServeContext(ctx)
		defer stop()
		require.True(t, started())
		signal()
		require.NoError(t, serveCtx.Err(), "serveCtx outlives ctx once the server has started")
		assert.True(t, started(), "started keeps its answer")
		stop()
		require.ErrorIs(t, serveCtx.Err(), context.Canceled)
	})
	t.Run("KeepsValues", func(t *testing.T) {
		serveCtx, _, stop := newServeContext(logging.TestContext(t.Context()))
		defer stop()
		assert.NotNil(t, logging.RequireLoggerFromContext(serveCtx))
	})
}

// fakeEventRecorderManager stands in for the real one, which replaces klog's global
// logger the first time it is asked for a namespace's recorder, racing with the
// informer's logging.
type fakeEventRecorderManager struct{}

func (fakeEventRecorderManager) Get(context.Context, string) record.EventRecorder {
	return record.NewFakeRecorder(1)
}

// The caches and the event controller keep running from the shutdown signal until
// stop, while in-flight requests drain: those requests read the caches, and an event
// received after the event controller has closed its queue would panic.
func TestServeContextOutlivesShutdownSignal(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	signalCtx, signal := context.WithCancel(ctx)
	serveCtx, started, stop := newServeContext(signalCtx)
	defer stop()

	informer := kubeinformers.NewSharedInformerFactory(fakekube.NewClientset(), 0).Core().V1().ConfigMaps().Informer()
	informerDone := make(chan struct{})
	go func() {
		informer.RunWithContext(serveCtx)
		close(informerDone)
	}()
	require.True(t, cache.WaitForCacheSync(serveCtx.Done(), informer.HasSynced))

	eventController := event.NewController(ctx, instanceid.NewService(""), fakeEventRecorderManager{}, 1, 1, true, nil)
	eventsDone := make(chan struct{})
	go func() {
		eventController.Run(serveCtx)
		close(eventsDone)
	}()

	require.True(t, started())
	signal()

	// a request still being drained
	binding := &wfv1.WorkflowEventBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "my-binding", Namespace: "my-ns"},
		Spec:       wfv1.WorkflowEventBindingSpec{Event: wfv1.Event{Selector: "false"}},
	}
	reqCtx := context.WithValue(ctx, auth.WfKey, fakewf.NewClientset(binding))
	_, err := eventController.ReceiveEvent(reqCtx, &eventpkg.EventRequest{Namespace: "my-ns", Payload: &wfv1.Item{}})
	require.NoError(t, err)
	assert.False(t, informer.IsStopped(), "the caches outlive the shutdown signal")
	select {
	case <-eventsDone:
		t.Fatal("the event controller stopped before the requests drained")
	default:
	}

	stop()
	for name, done := range map[string]<-chan struct{}{"informer": informerDone, "event controller": eventsDone} {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s did not stop", name)
		}
	}
	assert.True(t, informer.IsStopped())
}
