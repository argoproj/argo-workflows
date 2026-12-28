package substrate

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

// classify wraps an error from the control API that is worth retrying with
// backoff, and returns any other error, or nil, unchanged.
func classify(err error) error {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		// The control API, or a worker it needs, could not be reached or did
		// not answer in time.
		return actors.Unavailable(err)
	case codes.ResourceExhausted, codes.Aborted:
		// ResourceExhausted: no worker has room for the actor, which
		// ResumeActor answers at once instead of queueing the call. An actor
		// larger than every worker its worker selector picks gets
		// FailedPrecondition, which is not retried.
		// Aborted: a concurrent update won, the worker went away, or the
		// resource no longer has the uid or version the call was guarded with.
		return actors.Transient(err)
	default:
		return err
	}
}

// isCode reports whether err is a gRPC error with the given code.
func isCode(err error, code codes.Code) bool {
	return status.Code(err) == code
}
