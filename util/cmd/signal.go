package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// ShutdownContext returns a copy of ctx that is cancelled when the process
// receives SIGTERM (as sent by the kubelet when it stops a pod) or SIGINT.
// The default signal behaviour is restored as soon as the context is done,
// so a second signal kills the process even while shutdown is still running.
func ShutdownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

// StartupContext returns a context with ctx's values that ctx being done cancels until
// started is called, so a shutdown signal aborts startup. Call started once, when startup
// is done: it reports whether ctx was still running, and from then on only stop cancels
// the context. If started returns false, the context is cancelled.
func StartupContext(ctx context.Context) (startupCtx context.Context, started func() bool, stop context.CancelFunc) {
	startupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	detach := context.AfterFunc(ctx, cancel)
	started = func() bool {
		detach()
		// Not detach's result: ctx is done slightly before it runs its AfterFuncs, and
		// detach reports success in between.
		if ctx.Err() != nil {
			cancel()
			return false
		}
		return true
	}
	stop = func() {
		detach()
		cancel()
	}
	return startupCtx, started, stop
}
