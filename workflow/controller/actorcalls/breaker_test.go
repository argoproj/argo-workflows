package actorcalls

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/workflow/actors"
)

func TestActorBreakerWindows(t *testing.T) {
	b := NewBreaker(10 * time.Second)
	start := newTestClock().now()
	at := start.Add

	probe, err := b.allow(at(0))
	require.NoError(t, err)
	assert.False(t, probe, "closed")
	b.Record(false, actors.Transient(errors.New("no worker has room")), at(0))
	_, err = b.allow(at(0))
	require.NoError(t, err, "an answer asking to retry does not open it")

	b.Record(false, unavailableErr(), at(0))
	_, err = b.allow(at(29 * time.Second))
	require.Error(t, err)
	assert.True(t, actors.IsTransient(err))
	assert.False(t, actors.IsUnavailable(err), "a skipped call is not itself an unavailable answer")
	b.Record(false, unavailableErr(), at(29*time.Second))
	probe, err = b.allow(at(30 * time.Second))
	require.NoError(t, err, "a late answer from before it opened does not extend the window")
	assert.True(t, probe)
	_, err = b.allow(at(31 * time.Second))
	require.Error(t, err, "one probe at a time")

	// Each failed probe doubles the window, up to ten first windows.
	now := at(30 * time.Second)
	for _, window := range []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, 300 * time.Second, 300 * time.Second} {
		b.Record(true, unavailableErr(), now)
		_, err = b.allow(now.Add(window - time.Nanosecond))
		require.Error(t, err, "window %s", window)
		now = now.Add(window)
		probe, err = b.allow(now)
		require.NoError(t, err)
		require.True(t, probe)
	}

	// A probe that never reports back is given up after a window.
	_, err = b.allow(now.Add(300*time.Second - time.Nanosecond))
	require.Error(t, err)
	now = now.Add(300 * time.Second)
	probe, err = b.allow(now)
	require.NoError(t, err)
	assert.True(t, probe)

	b.Record(true, actors.ErrNotFound, now)
	probe, err = b.allow(now)
	require.NoError(t, err, "any other answer closes it")
	assert.False(t, probe)
}
