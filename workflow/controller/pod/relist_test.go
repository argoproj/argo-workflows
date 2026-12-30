package pod

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	informerutil "github.com/argoproj/argo-workflows/v4/util/informer"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
)

// TestPodInformerReplays checks that the pod informer never resyncs, and pins
// the resource-version check in eventHandlers, which stops a relist's replay of
// an unchanged pod from running the callback.
func TestPodInformerReplays(t *testing.T) {
	// significantPodChange would drop the replay too, hiding a missing
	// resource-version check.
	t.Setenv("ALL_POD_CHANGES_SIGNIFICANT", "true")
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		clientSet := fake.NewClientset(&apiv1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:            "unchanged",
			Namespace:       "ns",
			ResourceVersion: "1",
			Labels:          map[string]string{common.LabelKeyWorkflow: "wf", common.LabelKeyCompleted: "false"},
		}})
		var watchers []*watch.FakeWatcher
		clientSet.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			w := watch.NewFake()
			watchers = append(watchers, w)
			return true, w, nil
		})

		var callbacks, replays int
		namespace, instanceID := "ns", ""
		c := &Controller{
			log:         logging.RequireLoggerFromContext(ctx),
			podInformer: newInformer(clientSet, &instanceID, &namespace),
			callBack: func(context.Context, *apiv1.Pod, *apiv1.Pod) error {
				callbacks++
				return nil
			},
		}
		_, err := c.podInformer.AddEventHandler(c.eventHandlers(ctx))
		require.NoError(t, err)
		_, err = c.podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			UpdateFunc: func(oldObj, newObj any) {
				if informerutil.ResourceVersionUnchanged(oldObj, newObj) {
					replays++
				}
			},
		})
		require.NoError(t, err)

		go c.podInformer.RunWithContext(ctx)
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		require.Len(t, watchers, 1)
		require.Equal(t, 1, callbacks, "the initial add runs the callback")
		require.Zero(t, replays, "the informer never resyncs")

		// Expire the watch, and give the reflector time to back off and relist.
		watchers[0].Error(&apierr.NewResourceExpired("too old resource version").ErrStatus)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, 1, replays, "the relist replays the unchanged pod")
		assert.Equal(t, 1, callbacks, "the replay doesn't run the callback")
	})
}
