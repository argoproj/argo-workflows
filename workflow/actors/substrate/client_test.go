package substrate

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// blackHole accepts TCP connections and never writes to them, as an address
// whose traffic is dropped behaves once the connection is made: the TLS
// handshake never completes.
func blackHole(t *testing.T) string {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = lis.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return lis.Addr().String()
}

// assertCutByCallTimeout checks that err is the transient error of a call
// that actors.substrate.callTimeout cut after about timeout.
func assertCutByCallTimeout(t *testing.T, err error, elapsed, timeout time.Duration) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, actors.IsTransient(err), "transient: %v", err)
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.ErrorContains(t, err, "within "+timeout.String()+" (actors.substrate.callTimeout)")
	assert.GreaterOrEqual(t, elapsed, timeout)
	assert.Less(t, elapsed, timeout+2*time.Second, "not held for gRPC's connect timeout")
}

// TestCallTimeoutBlackHoledAddress checks that a call to a control API that
// accepts the connection and never answers ends at callTimeout with a
// transient error.
func TestCallTimeoutBlackHoledAddress(t *testing.T) {
	cfg := testConfig()
	cfg.Substrate.Address = blackHole(t)
	cfg.Substrate.CAFile = writeCA(t)
	cfg.Substrate.TokenFile = filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(cfg.Substrate.TokenFile, []byte("token"), 0o600))
	timeout := 300 * time.Millisecond
	cfg.Substrate.CallTimeout = &metav1.Duration{Duration: timeout}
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
		cfg := testConfig()
		timeout := 300 * time.Millisecond
		cfg.Substrate.CallTimeout = &metav1.Duration{Duration: timeout}
		r, err := NewForConn(cfg, dialUnanswered(t))
		require.NoError(t, err)

		began := time.Now()
		_, err = r.Status(t.Context(), ref("abc-1"))
		assertCutByCallTimeout(t, err, time.Since(began), timeout)
	})
	t.Run("earlier caller deadline", func(t *testing.T) {
		r, err := NewForConn(testConfig(), dialUnanswered(t)) // the default 10s
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		began := time.Now()
		_, err = r.Status(ctx, ref("abc-1"))
		elapsed := time.Since(began)
		require.Error(t, err)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		assert.NotContains(t, err.Error(), "callTimeout", "the caller's deadline cut the call")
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
	assert.Equal(t, time.Minute, long.timeoutFor(ateapi.Control_ResumeActor_FullMethodName, &ateapi.ResumeActorRequest{}), "a longer callTimeout applies")
}
