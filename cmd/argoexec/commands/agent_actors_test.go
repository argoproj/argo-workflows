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
// context ends, or until it fails with fail's error.
type fakeListener struct {
	served  chan struct{}
	stopped chan struct{}
	fail    chan error
}

func newFakeListener() *fakeListener {
	return &fakeListener{served: make(chan struct{}), stopped: make(chan struct{}), fail: make(chan error)}
}

func (l *fakeListener) serve(ctx context.Context) (<-chan error, error) {
	close(l.served)
	done := make(chan error, 1)
	go func() {
		var err error
		select {
		case <-ctx.Done():
		case err = <-l.fail:
		}
		// Stopped before it reports, as the listener's Serve has returned
		// by then.
		close(l.stopped)
		done <- err
	}()
	return done, nil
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
	err := runAgentServingActors(ctx, func(context.Context) error { ran = true; return nil }, func(context.Context) (<-chan error, error) { return nil, listenFailed })
	require.ErrorIs(t, err, listenFailed)
	assert.False(t, ran)
}

// TestActorListenerFailureStopsAgent checks that argo-agent exits with an
// error when the actor listener fails, whether its agent still runs or
// has returned because the workflow completed, so its container is
// restarted.
func TestActorListenerFailureStopsAgent(t *testing.T) {
	for name, agentReturns := range map[string]bool{"agent running": false, "workflow completed": true} {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			l := newFakeListener()
			agentStopped := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- runAgentServingActors(ctx, func(ctx context.Context) error {
					defer close(agentStopped)
					if !agentReturns {
						<-ctx.Done()
					}
					return nil
				}, l.serve)
			}()
			<-l.served
			if agentReturns {
				<-agentStopped
			}
			acceptFailed := errors.New("accept failed")
			l.fail <- acceptFailed
			select {
			case err := <-done:
				require.ErrorIs(t, err, acceptFailed)
				require.EqualError(t, err, "stopped serving actors: accept failed")
			case <-time.After(5 * time.Second):
				t.Fatal("argo-agent did not exit when its actor listener failed")
			}
			select {
			case <-agentStopped:
			default:
				t.Fatal("the agent still runs")
			}
		})
	}
}

// TestAgentErrorOnceActorListenerStopped checks that when the actor listener
// stops cleanly, as at SIGTERM, while the agent still runs, argo-agent stops
// the agent and returns what the agent returns.
func TestAgentErrorOnceActorListenerStopped(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	agentFailed := errors.New("agent failed while stopping")
	stopped := make(chan error, 1)
	stopped <- nil
	err := runAgentServingActors(ctx, func(ctx context.Context) error {
		<-ctx.Done()
		return agentFailed
	}, func(context.Context) (<-chan error, error) { return stopped, nil })
	require.ErrorIs(t, err, agentFailed)
}
