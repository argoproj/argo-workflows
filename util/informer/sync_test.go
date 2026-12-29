package informer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func neverSynced() bool { return false }

func TestWaitForCacheSync(t *testing.T) {
	t.Run("Synced", func(t *testing.T) {
		assert.True(t, WaitForCacheSync(t.Context(), nil, func() bool { return true }))
	})
	t.Run("ContextDone", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.False(t, WaitForCacheSync(ctx, nil, neverSynced))
	})
	t.Run("StopChannelClosed", func(t *testing.T) {
		stopCh := make(chan struct{})
		close(stopCh)
		assert.False(t, WaitForCacheSync(t.Context(), stopCh, neverSynced))
	})
}
