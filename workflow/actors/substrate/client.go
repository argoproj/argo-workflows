package substrate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// snapshotCallTimeout bounds the calls that wait for a snapshot to be
// stored, which can take far longer than actors.substrate.callTimeout: those
// calls are made only after an earlier call in the same operation was
// answered.
const snapshotCallTimeout = 10 * time.Minute

// resumeCallTimeout bounds ResumeActor, which returns only once the actor
// runs and its executor answers Agent Substrate's wake-up probe, which may
// take up to 30s. The controller makes the call from its actor pool, so no
// workflow worker waits for it.
const resumeCallTimeout = 40 * time.Second

// dial opens a connection to the control API: TLS against the configured
// certificate authorities, and the token file's token on every call. It does
// not connect until the first call.
func dial(cfg *config.SubstrateConfig) (*grpc.ClientConn, error) {
	pem, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("read actors.substrate.caFile: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("actors.substrate.caFile %s holds no PEM certificate", cfg.CAFile)
	}
	tlsConfig := &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}
	return grpc.NewClient(cfg.Address,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithPerRPCCredentials(tokenCredentials{file: cfg.TokenFile}),
	)
}

// tokenCredentials sends the token in file as a bearer token, reading the
// file on every call: the token is a projected ServiceAccount token, which
// the kubelet rotates.
type tokenCredentials struct {
	file string
	// insecure lets tests send the token without TLS.
	insecure bool
}

func (c tokenCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	data, err := os.ReadFile(c.file)
	if err != nil {
		return nil, fmt.Errorf("read actors.substrate.tokenFile: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return nil, fmt.Errorf("actors.substrate.tokenFile %s is empty", c.file)
	}
	return map[string]string{"authorization": "Bearer " + token}, nil
}

func (c tokenCredentials) RequireTransportSecurity() bool { return !c.insecure }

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
		// first: say which setting cut the call, if one did.
		if timeout == c.timeout {
			return fmt.Errorf("no answer from Agent Substrate within %s (actors.substrate.callTimeout): %w", timeout, err)
		}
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
// resume, and the configured timeout for the rest, or the configured one if
// it is longer.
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
