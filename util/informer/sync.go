package informer

import (
	"context"

	"k8s.io/client-go/tools/cache"
)

// WaitForCacheSync waits for the caches to sync, and stops waiting when ctx is
// done or stopCh is closed, whichever comes first. It returns whether the caches
// synced. A nil stopCh never closes.
func WaitForCacheSync(ctx context.Context, stopCh <-chan struct{}, cacheSyncs ...cache.InformerSynced) bool {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-waitCtx.Done():
		}
	}()
	return cache.WaitForCacheSync(waitCtx.Done(), cacheSyncs...)
}
