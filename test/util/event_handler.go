package util

import (
	"k8s.io/client-go/tools/cache"
)

// UntypedEventHandler registers h on a stub informer through
// cache.NewTypedSharedIndexInformer, and returns the untyped handler client-go
// wraps it in. A test can then deliver events the way an informer does,
// cache.DeletedFinalStateUnknown tombstones included, and they go through
// client-go's own conversion to the typed events h receives.
func UntypedEventHandler[T cache.Object](h cache.TypedResourceEventHandler[T]) cache.ResourceEventHandler {
	r := &HandlerRecorder{}
	if _, err := cache.NewTypedSharedIndexInformer[T](r).AddTypedEventHandler(h); err != nil {
		panic(err)
	}
	return r.Handlers[0]
}

// HandlerRecorder is a cache.SharedIndexInformer that records the handlers
// registered on it and does nothing else. Wrap an informer in it to capture
// the handlers code under test registers. Unimplemented methods fall through
// to the embedded informer, which may be nil.
type HandlerRecorder struct {
	cache.SharedIndexInformer
	Handlers []cache.ResourceEventHandler
}

func (r *HandlerRecorder) AddEventHandler(h cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	r.Handlers = append(r.Handlers, h)
	return nil, nil
}

func (r *HandlerRecorder) AddEventHandlerWithOptions(h cache.ResourceEventHandler, _ cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	return r.AddEventHandler(h)
}
