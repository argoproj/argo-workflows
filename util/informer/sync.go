package informer

import (
	"context"

	"k8s.io/client-go/tools/cache"
)

// RunAndSync runs informer until ctx is done, and blocks until its cache has synced. It
// returns false, with the cache unsynced, if ctx is done first. what describes the cache
// in the logs.
func RunAndSync(ctx context.Context, informer cache.SharedIndexInformer, what string) bool {
	go informer.RunWithContext(ctx)
	return cache.WaitFor(ctx, what, informer.HasSyncedChecker())
}
