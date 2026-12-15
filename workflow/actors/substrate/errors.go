package substrate

import (
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// unavailableCodes are the transient gRPC codes that say Agent Substrate
// could not be reached or did not answer in time, rather than that it
// answered and asked to try again.
var unavailableCodes = []codes.Code{codes.Unavailable, codes.DeadlineExceeded}

// transientCodes are the gRPC codes worth retrying with backoff:
//   - ResourceExhausted: no worker has room for the actor (ResumeActor),
//     which Agent Substrate returns at once instead of queueing the call.
//     An actor larger than every worker its worker selector picks gets
//     FailedPrecondition instead, which is not retried.
//   - Unavailable: the control API, or a worker it needs, cannot be reached.
//   - Aborted: a concurrent update won, the worker went away, or the actor
//     no longer has the uid or version a call was guarded with; Agent
//     Substrate says to read the actor again and retry.
//   - DeadlineExceeded: the call took longer than its context allowed.
var transientCodes = []codes.Code{codes.ResourceExhausted, codes.Unavailable, codes.Aborted, codes.DeadlineExceeded}

// classify wraps an error from the control API as actors.Transient if it is
// worth retrying, as actors.Unavailable if Agent Substrate could not be
// reached or did not answer in time, and returns any other error unchanged.
func classify(err error) error {
	if err == nil {
		return nil
	}
	code := status.Code(err)
	if slices.Contains(unavailableCodes, code) {
		return actors.Unavailable(err)
	}
	if slices.Contains(transientCodes, code) {
		return actors.Transient(err)
	}
	return err
}

// isCode reports whether err is a gRPC error with the given code.
func isCode(err error, code codes.Code) bool {
	return err != nil && status.Code(err) == code
}
