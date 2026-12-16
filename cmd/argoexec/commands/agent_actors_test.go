package commands

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// fakeListener stands in for the actor listener: it serves until its
// context ends or it is stopped, and its stop waits for that.
type fakeListener struct {
	served  chan struct{}
	stopped chan struct{}
}

func newFakeListener() *fakeListener {
	return &fakeListener{served: make(chan struct{}), stopped: make(chan struct{})}
}

func (l *fakeListener) serve(ctx context.Context) (func(), error) {
	close(l.served)
	return goUntilStopped(ctx, func(ctx context.Context) {
		<-ctx.Done()
		close(l.stopped)
	}), nil
}

// TestAgentFailureStopsActorListener checks that argo-agent exits when its
// task set agent fails, stopping the actor listener, so its container is
// restarted.
func TestAgentFailureStopsActorListener(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	l := newFakeListener()
	watchFailed := errors.New("watch failed")
	done := make(chan error, 1)
	go func() {
		done <- runAgentServingActors(ctx, func(context.Context) error {
			<-l.served
			return watchFailed
		}, l.serve)
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, watchFailed)
	case <-time.After(5 * time.Second):
		t.Fatal("argo-agent did not exit when its agent failed")
	}
	select {
	case <-l.stopped:
	default:
		t.Fatal("the actor listener still serves")
	}
}

// TestActorListenerOutlivesCompletedWorkflow checks that once the workflow
// completes the actor listener keeps serving, for the interrupts of actor
// steps still running, until argo-agent is told to stop.
func TestActorListenerOutlivesCompletedWorkflow(t *testing.T) {
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	defer cancel()
	l := newFakeListener()
	done := make(chan error, 1)
	go func() {
		done <- runAgentServingActors(ctx, func(context.Context) error { return nil }, l.serve)
	}()
	select {
	case err := <-done:
		t.Fatalf("argo-agent exited when the workflow completed: %v", err)
	case <-l.stopped:
		t.Fatal("the actor listener stopped when the workflow completed")
	case <-time.After(200 * time.Millisecond):
	}
	cancel() // SIGTERM
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("argo-agent did not exit at SIGTERM")
	}
	select {
	case <-l.stopped:
	default:
		assert.Fail(t, "the actor listener still serves")
	}
}

// TestActorListenerFailsToStart checks that argo-agent does not run its
// agent when the actor listener cannot start.
func TestActorListenerFailsToStart(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	listenFailed := errors.New("address in use")
	ran := false
	err := runAgentServingActors(ctx, func(context.Context) error { ran = true; return nil }, func(context.Context) (func(), error) { return nil, listenFailed })
	require.ErrorIs(t, err, listenFailed)
	assert.False(t, ran)
}
