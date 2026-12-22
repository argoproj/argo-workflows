package substrate

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/fakesubstrate"
)

// assertCutByCallTimeout checks that err is the transient error of a call
// that callTimeout cut after about timeout.
func assertCutByCallTimeout(t *testing.T, err error, elapsed, timeout time.Duration) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, actors.IsTransient(err), "transient: %v", err)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.ErrorContains(t, err, "no answer from Agent Substrate within "+timeout.String())
	assert.GreaterOrEqual(t, elapsed, timeout)
	assert.Less(t, elapsed, timeout+2*time.Second, "not held for gRPC's connect timeout")
}

// shortCallTimeout sets callTimeout to timeout for the test.
func shortCallTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	old := callTimeout
	callTimeout = timeout
	t.Cleanup(func() { callTimeout = old })
}

// writeToken writes token to a file that lasts as long as the test, and
// returns its path.
func writeToken(t *testing.T, token string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(file, []byte(token+"\n"), 0o600))
	return file
}

// TestDial checks that New's connection verifies the control API's TLS
// certificate against actors.substrate.caFile and sends the token file's
// token as a bearer token.
func TestDial(t *testing.T) {
	certFile, keyFile := fakesubstrate.WriteCert(t, "localhost")
	creds, err := credentials.NewServerTLSFromFile(certFile, keyFile)
	require.NoError(t, err)
	srv := fakesubstrate.New()
	srv.RequireToken("secret")
	gs := grpc.NewServer(grpc.Creds(creds), grpc.UnaryInterceptor(srv.Interceptor))
	srv.Register(gs)
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	runtime := func(t *testing.T, caFile, token string) *Runtime {
		cfg := testConfig()
		cfg.Substrate.Address = lis.Addr().String()
		cfg.Substrate.CAFile = caFile
		cfg.Substrate.TokenFile = writeToken(t, token)
		r, err := New(cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	t.Run("token and CA", func(t *testing.T) {
		_, err := runtime(t, certFile, "secret").Status(t.Context(), ref("abc-1"))
		require.ErrorIs(t, err, actors.ErrNotFound, "the call was answered")
	})
	t.Run("wrong token", func(t *testing.T) {
		_, err := runtime(t, certFile, "other").Status(t.Context(), ref("abc-1"))
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})
	t.Run("other CA", func(t *testing.T) {
		otherCA, _ := fakesubstrate.WriteCert(t, "localhost")
		_, err := runtime(t, otherCA, "secret").Status(t.Context(), ref("abc-1"))
		assert.Equal(t, codes.Unavailable, status.Code(err))
		require.ErrorContains(t, err, "certificate")
	})
	t.Run("empty token file", func(t *testing.T) {
		before := len(srv.Calls())
		_, err := runtime(t, certFile, "").Status(t.Context(), ref("abc-1"))
		require.ErrorContains(t, err, "read empty token")
		assert.Len(t, srv.Calls(), before, "no call goes out without a token")
	})
}

// TestCallTimeoutBlackHoledAddress checks that a call to a control API that
// accepts the connection and never answers ends at callTimeout with a
// transient error.
func TestCallTimeoutBlackHoledAddress(t *testing.T) {
	timeout := 300 * time.Millisecond
	shortCallTimeout(t, timeout)
	cfg := testConfig()
	cfg.Substrate.Address = fakesubstrate.BlackHole(t)
	cfg.Substrate.CAFile, _ = fakesubstrate.WriteCert(t, "localhost")
	cfg.Substrate.TokenFile = writeToken(t, "token")
	r, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	began := time.Now()
	_, err = r.Status(t.Context(), ref("abc-1"))
	assertCutByCallTimeout(t, err, time.Since(began), timeout)
}

// unanswered is a control API whose GetActor never answers.
type unanswered struct {
	ateapi.UnimplementedControlServer
}

func (unanswered) GetActor(ctx context.Context, _ *ateapi.GetActorRequest) (*ateapi.Actor, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func dialUnanswered(t *testing.T) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	ateapi.RegisterControlServer(srv, unanswered{})
	go func() { _ = srv.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///unanswered",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(); srv.Stop() })
	return conn
}

// TestCallTimeoutUnansweredCall checks that a call the control API takes and
// never answers ends at callTimeout with a transient error, and that a
// caller's earlier deadline is kept.
func TestCallTimeoutUnansweredCall(t *testing.T) {
	t.Run("callTimeout", func(t *testing.T) {
		timeout := 300 * time.Millisecond
		shortCallTimeout(t, timeout)
		r := newRuntime(testConfig(), dialUnanswered(t))

		began := time.Now()
		_, err := r.Status(t.Context(), ref("abc-1"))
		assertCutByCallTimeout(t, err, time.Since(began), timeout)
	})
	t.Run("earlier caller deadline", func(t *testing.T) {
		r := newRuntime(testConfig(), dialUnanswered(t)) // the default 10s
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		began := time.Now()
		_, err := r.Status(ctx, ref("abc-1"))
		elapsed := time.Since(began)
		require.Error(t, err)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		assert.NotContains(t, err.Error(), "no answer from Agent Substrate", "the caller's deadline cut the call")
		assert.Less(t, elapsed, 2*time.Second)
	})
}

func TestCallTimeoutFor(t *testing.T) {
	c := timeoutConn{timeout: 5 * time.Second}
	suspend := func(mode ateapi.DurabilityMode) *ateapi.SuspendActorRequest {
		return &ateapi.SuspendActorRequest{Options: &ateapi.SuspendOptions{Mode: mode}}
	}
	assert.Equal(t, 5*time.Second, c.timeoutFor(ateapi.Control_GetActor_FullMethodName, &ateapi.GetActorRequest{}))
	assert.Equal(t, 5*time.Second, c.timeoutFor(ateapi.Control_SuspendActor_FullMethodName, suspend(ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS)))
	assert.Equal(t, snapshotCallTimeout, c.timeoutFor(ateapi.Control_SuspendActor_FullMethodName, suspend(ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS)), "a checkpoint waits for its snapshot")
	assert.Equal(t, snapshotCallTimeout, c.timeoutFor(ateapi.Control_CreateTag_FullMethodName, &ateapi.CreateTagRequest{}), "a fork tag waits for its snapshot")
	assert.Equal(t, resumeCallTimeout, c.timeoutFor(ateapi.Control_ResumeActor_FullMethodName, &ateapi.ResumeActorRequest{}), "a resume waits for the wake-up probe")
	long := timeoutConn{timeout: time.Minute}
	assert.Equal(t, time.Minute, long.timeoutFor(ateapi.Control_ResumeActor_FullMethodName, &ateapi.ResumeActorRequest{}), "a longer timeout applies")
}
