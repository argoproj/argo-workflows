package substrate

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/oauth"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/transport"

	"github.com/argoproj/argo-workflows/v4/config"
	tlsutil "github.com/argoproj/argo-workflows/v4/util/tls"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// snapshotCallTimeout bounds the calls that wait for a snapshot to be
// stored, which can take far longer than callTimeout: those
// calls are made only after an earlier call in the same operation was
// answered.
const snapshotCallTimeout = 10 * time.Minute

// resumeCallTimeout bounds ResumeActor, which returns only once the actor
// runs and its executor answers Agent Substrate's wake-up probe, which may
// take up to 30s. The controller makes the call from its actor pool, so no
// workflow worker waits for it.
const resumeCallTimeout = 40 * time.Second

// callTimeout bounds every other call to the control API, so an Agent
// Substrate that cannot be reached, or does not answer, fails the call
// instead of holding up the actor call pool. Tests shorten it.
var callTimeout = 10 * time.Second

// dial opens a connection to the control API: TLS against the configured
// certificate authorities, and the token file's token as a bearer token on
// every call, read again once a minute because the kubelet rotates it. It
// does not connect until the first call.
func dial(cfg *config.SubstrateConfig) (*grpc.ClientConn, error) {
	tlsConfig, err := tlsutil.GetClientTLSConfig("", "", cfg.CAFile, false)
	if err != nil {
		return nil, fmt.Errorf("read actors.substrate.caFile: %w", err)
	}
	return grpc.NewClient(cfg.Address,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithPerRPCCredentials(oauth.TokenSource{TokenSource: transport.NewCachedFileTokenSource(cfg.TokenFile)}),
	)
}

// timeoutConn gives every call on conn a deadline, so a control API that
// cannot be reached, or does not answer, fails the call with
// DeadlineExceeded, which classify makes transient, instead of holding up
// the caller. A caller whose own deadline is earlier keeps it.
type timeoutConn struct {
	conn    grpc.ClientConnInterface
	timeout time.Duration
}

func (c timeoutConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	timeout := c.timeoutFor(method, args)
	deadline := time.Now().Add(timeout)
	callerDeadline, ok := ctx.Deadline()
	ours := !ok || deadline.Before(callerDeadline)
	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	err := c.conn.Invoke(callCtx, method, args, reply, opts...)
	if ours && status.Code(err) == codes.DeadlineExceeded {
		// Our deadline, not the caller's, which the server may have enforced
		// first.
		return fmt.Errorf("no answer from Agent Substrate within %s: %w", timeout, err)
	}
	return err
}

// NewStream is not bounded: the control API has no streaming calls.
func (c timeoutConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.conn.NewStream(ctx, desc, method, opts...)
}

// timeoutFor returns the deadline of a call: snapshotCallTimeout for the
// calls that wait for a snapshot to be stored, resumeCallTimeout for a
// resume, and c.timeout for the rest, or c.timeout if it is longer.
func (c timeoutConn) timeoutFor(method string, args any) time.Duration {
	switch method {
	case ateapi.Control_ResumeActor_FullMethodName:
		return max(c.timeout, resumeCallTimeout)
	case ateapi.Control_CreateTag_FullMethodName:
		return max(c.timeout, snapshotCallTimeout)
	case ateapi.Control_SuspendActor_FullMethodName:
		if req, ok := args.(*ateapi.SuspendActorRequest); ok && req.GetOptions().GetMode() == ateapi.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS {
			return max(c.timeout, snapshotCallTimeout)
		}
	}
	return c.timeout
}
