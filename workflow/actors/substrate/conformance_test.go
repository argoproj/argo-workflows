package substrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/fake"
	"github.com/argoproj/argo-workflows/v4/workflow/actors/substrate/ateapi"
)

// conformant is a runtime under the conformance test, and ways to put one of
// its actors in a state.
type conformant struct {
	actors.Runtime
	crash func(t *testing.T, name, reason string)
	// resuming starts the suspended actor name and leaves it resuming.
	resuming func(t *testing.T, name string)
}

// runtimes returns the runtimes the conformance test runs against: the
// Substrate runtime over the fake control API, and the in-memory fake the
// controller's tests use. Both must behave the same.
func runtimes() map[string]func(t *testing.T) conformant {
	return map[string]func(t *testing.T) conformant{
		"substrate": func(t *testing.T) conformant {
			r, srv := newTestRuntime(t, testConfig())
			return conformant{r, func(t *testing.T, name, reason string) {
				require.NoError(t, srv.Crash(namespace, name, reason))
			}, func(t *testing.T, name string) {
				require.NoError(t, srv.SetState(namespace, name, ateapi.ActorState_ACTOR_STATE_RESUMING))
			}}
		},
		"fake": func(t *testing.T) conformant {
			r := fake.New()
			r.AddNamespace(namespace)
			return conformant{r, func(t *testing.T, name, reason string) {
				require.NoError(t, r.Crash(ref(name), reason))
			}, func(t *testing.T, name string) {
				r.SetStartDelay(1)
				res, err := r.Start(t.Context(), actors.StartRequest{Actor: ref(name), Network: network()})
				require.NoError(t, err)
				require.False(t, res.Ready)
			}}
		},
	}
}

func state(t *testing.T, r actors.Runtime, name string) actors.State {
	t.Helper()
	st, err := r.Status(t.Context(), ref(name))
	require.NoError(t, err)
	return st.State
}

// TestConformance runs the same scenarios against every runtime in
// runtimes, so that the fake the controller's tests use does what the
// Substrate runtime does.
func TestConformance(t *testing.T) {
	for name, newRuntime := range runtimes() {
		t.Run(name, func(t *testing.T) {
			t.Run("lifecycle", func(t *testing.T) {
				r := newRuntime(t)
				ctx := t.Context()
				start(t, r, req("abc-1"))
				assert.Equal(t, actors.StateRunning, state(t, r, "abc-1"))

				require.NoError(t, r.Suspend(ctx, ref("abc-1")))
				assert.Equal(t, actors.StateSuspended, state(t, r, "abc-1"))
				gen, stored, err := r.Checkpoint(ctx, ref("abc-1"))
				require.NoError(t, err)
				assert.Equal(t, int64(2), gen, "after the first snapshot, from the image")
				assert.True(t, stored)

				start(t, r, resume())
				require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: ref("abc-1"), Generation: gen}))
				assert.Equal(t, actors.StateSuspended, state(t, r, "abc-1"))
				var mismatch *actors.GenerationMismatchError
				require.ErrorAs(t, r.Revert(ctx, actors.RevertRequest{Actor: ref("abc-1"), Generation: gen - 1}), &mismatch)
				assert.Equal(t, actors.GenerationMismatchError{Actor: ref("abc-1"), Found: gen, Stored: true, Want: gen - 1}, *mismatch)

				require.NoError(t, r.Delete(ctx, ref("abc-1")))
				require.NoError(t, r.Delete(ctx, ref("abc-1")), "repeatable")
				_, err = r.Status(ctx, ref("abc-1"))
				require.ErrorIs(t, err, actors.ErrNotFound)
			})
			t.Run("refusals", func(t *testing.T) {
				r := newRuntime(t)
				ctx := t.Context()
				_, err := r.Start(ctx, resume())
				require.ErrorIs(t, err, actors.ErrNotFound)
				both := req("abc-1")
				both.ForkFrom = "abc-src"
				_, err = r.Start(ctx, both)
				require.EqualError(t, err, "at most one of Image and ForkFrom may be set")
				unpinned := req("abc-1")
				unpinned.Image = "python:3.13"
				_, err = r.Start(ctx, unpinned)
				require.ErrorContains(t, err, "must be pinned by digest")
				require.ErrorIs(t, r.Suspend(ctx, ref("abc-1")), actors.ErrNotFound)
				_, _, err = r.Checkpoint(ctx, ref("abc-1"))
				require.ErrorIs(t, err, actors.ErrNotFound)
				require.ErrorIs(t, r.Revert(ctx, actors.RevertRequest{Actor: ref("abc-1"), Generation: 1}), actors.ErrNotFound)

				other := req("abc-1")
				other.Actor.Namespace = "other"
				_, err = r.Start(ctx, other)
				require.ErrorIs(t, err, actors.ErrNamespaceNotServed)
			})
			t.Run("fork", func(t *testing.T) {
				r := newRuntime(t)
				ctx := t.Context()
				_, err := r.Start(ctx, fork("abc-src"))
				require.ErrorIs(t, err, actors.ErrSourceUnusable, "missing source")
				start(t, r, req("abc-src"))
				res, err := r.Start(ctx, fork("abc-src"))
				require.NoError(t, err)
				assert.Equal(t, actors.StartResult{Message: `waiting for actor "abc-src" to be suspended before forking`}, res)

				require.NoError(t, r.Suspend(ctx, ref("abc-src")))
				start(t, r, fork("abc-src"))
				gen, _, err := r.Checkpoint(ctx, ref("abc-fork"))
				require.NoError(t, err)
				assert.Equal(t, int64(2), gen, "after the first snapshot, the source's")
				require.NoError(t, r.Delete(ctx, ref("abc-fork")))
				assert.Equal(t, actors.StateSuspended, state(t, r, "abc-src"), "the source is left as it was")
			})
			t.Run("resuming", func(t *testing.T) {
				r := newRuntime(t)
				ctx := t.Context()
				start(t, r, req("abc-1"))
				gen, _, err := r.Checkpoint(ctx, ref("abc-1"))
				require.NoError(t, err)
				r.resuming(t, "abc-1")

				assert.Equal(t, actors.StateResuming, state(t, r, "abc-1"))
				assert.True(t, actors.IsTransient(r.Suspend(ctx, ref("abc-1"))))
				_, _, err = r.Checkpoint(ctx, ref("abc-1"))
				assert.True(t, actors.IsTransient(err))
				assert.True(t, actors.IsTransient(r.Revert(ctx, actors.RevertRequest{Actor: ref("abc-1"), Generation: gen})))
				start(t, r, resume())
				assert.Equal(t, actors.StateRunning, state(t, r, "abc-1"))
			})
			t.Run("crash", func(t *testing.T) {
				r := newRuntime(t)
				ctx := t.Context()
				start(t, r, req("abc-1"))
				gen, _, err := r.Checkpoint(ctx, ref("abc-1"))
				require.NoError(t, err)
				start(t, r, resume())
				r.crash(t, "abc-1", "OOMKilled")

				st, err := r.Status(ctx, ref("abc-1"))
				require.NoError(t, err)
				assert.Equal(t, actors.Status{State: actors.StateCrashed, Reason: "OOMKilled"}, st)
				_, err = r.Start(ctx, resume())
				require.ErrorIs(t, err, actors.ErrCrashed)
				require.ErrorIs(t, r.Suspend(ctx, ref("abc-1")), actors.ErrCrashed)
				_, _, err = r.Checkpoint(ctx, ref("abc-1"))
				require.ErrorIs(t, err, actors.ErrCrashed)
				_, err = r.Start(ctx, fork("abc-1"))
				require.ErrorIs(t, err, actors.ErrSourceUnusable)

				require.NoError(t, r.Revert(ctx, actors.RevertRequest{Actor: ref("abc-1"), Generation: gen}))
				assert.Equal(t, actors.Status{State: actors.StateSuspended}, func() actors.Status {
					st, err := r.Status(ctx, ref("abc-1"))
					require.NoError(t, err)
					return st
				}())
				start(t, r, resume())
			})
		})
	}
}
