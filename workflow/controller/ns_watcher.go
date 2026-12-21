package controller

import (
	"context"
	"errors"
	"strconv"
	"time"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	authutil "github.com/argoproj/argo-workflows/v4/util/auth"
	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

var (
	limitReq, _        = labels.NewRequirement(common.LabelParallelismLimit, selection.Exists, nil)
	nsResyncPeriod     = 5 * time.Minute
	errUnableToExtract = errors.New("was unable to extract limit")
)

type (
	updateFunc = func(string, int)
	resetFunc  = func(string)
)

func (wfc *WorkflowController) newNamespaceInformer(ctx context.Context, kubeclientset kubernetes.Interface) (cache.SharedIndexInformer, error) {
	ctx, log := logging.RequireLoggerFromContext(ctx).WithField("component", "ns_watcher").InContext(ctx)
	can, _ := authutil.CanI(ctx, wfc.kubeclientset, []string{"get", "watch", "list"}, "", metav1.NamespaceAll, "namespaces")
	if !can {
		log.Warn(ctx, "was unable to get permissions for get/watch/list verbs on the namespace resource, per-namespace parallelism will not work")
		return nil, nil
	}
	c := kubeclientset.CoreV1().Namespaces()

	labelSelector := labels.NewSelector().
		Add(*limitReq)

	listFunc := func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		opts.LabelSelector = labelSelector.String()
		return c.List(ctx, opts)
	}

	watchFunc := func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		opts.Watch = true
		opts.LabelSelector = labelSelector.String()
		return c.Watch(ctx, opts)
	}

	source := &cache.ListWatch{ListWithContextFunc: listFunc, WatchFuncWithContext: watchFunc}
	informer := cache.NewSharedIndexInformer(cache.ToListWatcherWithWatchListSemantics(source, kubeclientset), &apiv1.Namespace{}, nsResyncPeriod, cache.Indexers{})
	// The transform must return a *apiv1.Namespace: the typed handlers assert that type.
	//nolint:errcheck // the error only happens if the informer was already started, and it hasn't been
	informer.SetTransform(informerutil.StripManagedFields)

	_, err := cache.NewTypedSharedIndexInformer[*apiv1.Namespace](informer).AddTypedEventHandler(wfc.namespaceEventHandlers(ctx))
	if err != nil {
		return nil, err
	}
	return informer, nil
}

// namespaceEventHandlers keep the throttler's per-namespace parallelism in step
// with the namespaces' parallelism limit labels.
func (wfc *WorkflowController) namespaceEventHandlers(ctx context.Context) cache.TypedResourceEventHandlerFuncs[*apiv1.Namespace] {
	return cache.TypedResourceEventHandlerFuncs[*apiv1.Namespace]{
		AddFunc: func(ns *apiv1.Namespace) {
			updateNS(ctx, ns, wfc.throttler.UpdateNamespaceParallelism, wfc.throttler.ResetNamespaceParallelism)
		},

		UpdateFunc: func(oldNs, ns *apiv1.Namespace) {
			if !limitChanged(oldNs, ns) {
				return
			}
			updateNS(ctx, ns, wfc.throttler.UpdateNamespaceParallelism, wfc.throttler.ResetNamespaceParallelism)
		},

		// The name is known even for a delete the watch missed, when the
		// informer may have no last known state of the namespace.
		DeleteFunc: func(obj cache.DeletedObject[*apiv1.Namespace]) {
			deleteNS(ctx, obj.GetName(), wfc.throttler.ResetNamespaceParallelism)
		},
	}
}

func deleteNS(ctx context.Context, name string, resetFn resetFunc) {
	logging.RequireLoggerFromContext(ctx).WithField("namespace", name).Info(ctx, "reseting the namespace parallelism limits due to deletion event")
	resetFn(name)
}

func updateNS(ctx context.Context, ns *apiv1.Namespace, updateFn updateFunc, resetFn resetFunc) {
	log := logging.RequireLoggerFromContext(ctx)
	limit, err := extractLimit(ns)
	if errors.Is(err, errUnableToExtract) {
		resetFn(ns.Name)
		log.WithField("namespace", ns.Name).Info(ctx, "removing per-namespace parallelism, reverting to default")
		return
	} else if err != nil {
		log.WithField("namespace", ns.Name).WithError(err).Error(ctx, "was unable to extract the limit")
		return
	}
	log.WithFields(logging.Fields{"namespace": ns.Name, "limit": limit}).Info(ctx, "changing namespace parallelism limit")
	updateFn(ns.Name, limit)
}

func limitChanged(old *apiv1.Namespace, newNS *apiv1.Namespace) bool {
	oldLimit := old.GetLabels()[common.LabelParallelismLimit]
	newLimit := newNS.GetLabels()[common.LabelParallelismLimit]
	return oldLimit != newLimit
}

func extractLimit(ns *apiv1.Namespace) (int, error) {
	labels := ns.GetLabels()
	var limitString *string

	for lbl, value := range labels {
		if lbl == common.LabelParallelismLimit {
			limitString = &value
			break
		}
	}
	if limitString == nil {
		return 0, errUnableToExtract
	}

	integerValue, err := strconv.Atoi(*limitString)
	if err != nil {
		return 0, err
	}
	return integerValue, nil
}
