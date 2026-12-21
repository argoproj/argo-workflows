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

	workflowpkg "github.com/argoproj/argo-workflows/v4/pkg/apiclient/workflow"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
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

// blockingWorkflowServer holds GetWorkflow calls until release is closed.
type blockingWorkflowServer struct {
	workflowpkg.UnimplementedWorkflowServiceServer
	inCall, release chan struct{}
}

func (s *blockingWorkflowServer) GetWorkflow(context.Context, *workflowpkg.WorkflowGetRequest) (*wfv1.Workflow, error) {
	close(s.inCall)
	<-s.release
	return &wfv1.Workflow{}, nil
}

// shutdown only stops serving once the gRPC calls have finished: an event received
// after the event controller has stopped would panic.
func TestShutdownStopsServingAfterGRPCCalls(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	gatewayListener := bufconn.Listen(gatewayListenerBufferSize)
	grpcServer := grpc.NewServer()
	inCall, release := make(chan struct{}), make(chan struct{})
	workflowpkg.RegisterWorkflowServiceServer(grpcServer, &blockingWorkflowServer{inCall: inCall, release: release})
	go func() { _ = grpcServer.Serve(gatewayListener) }()
	conn, err := grpc.NewClient(gatewayEndpoint, gatewayDialOptions(gatewayListener, 1024*1024)...)
	require.NoError(t, err)
	defer conn.Close()
	callErr := make(chan error, 1)
	go func() {
		_, err := workflowpkg.NewWorkflowServiceClient(conn).GetWorkflow(ctx, &workflowpkg.WorkflowGetRequest{})
		callErr <- err
	}()
	<-inCall

	stopped, shutdownDone := make(chan struct{}), make(chan struct{})
	go func() {
		shutdown(ctx, &http.Server{}, grpcServer, func() { close(stopped) })
		close(shutdownDone)
	}()
	// The gRPC server stops accepting connections once shutdown has reached it.
	require.Eventually(t, func() bool {
		c, err := gatewayListener.Dial()
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	}, 10*time.Second, 10*time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("stopped serving while a gRPC call was in flight")
	default:
	}

	close(release)
	require.NoError(t, <-callErr)
	<-shutdownDone
	<-stopped
}
