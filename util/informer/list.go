package informer

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/pager"
)

// ListPages lists for an informer in pages of limit items. It returns every
// page's items with the first page's resourceVersion, which the reflector
// starts its watch from.
func ListPages(ctx context.Context, options metav1.ListOptions, limit int64, list func(context.Context, metav1.ListOptions) (runtime.Object, error)) (runtime.Object, error) {
	options.Limit = limit
	// With a limit, the API server reads at exactly the version asked for unless
	// told otherwise. The reflector relists from the version it has reached when a
	// watch from it expires, so an exact read would leave it watching from that
	// same expired version.
	if options.ResourceVersion != "" && options.ResourceVersion != "0" && options.ResourceVersionMatch == "" {
		options.ResourceVersionMatch = metav1.ResourceVersionMatchNotOlderThan
	}
	// WithAlloc copies each item, so that one cached object doesn't keep its whole
	// page in memory.
	obj, _, err := pager.New(list).ListWithAlloc(ctx, options)
	return obj, err
}
