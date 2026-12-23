package informer

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestRunAndSync(t *testing.T) {
	newInformer := func(client *fake.Clientset) cache.SharedIndexInformer {
		return informers.NewSharedInformerFactory(client, 0).Core().V1().ConfigMaps().Informer()
	}
	t.Run("Synced", func(t *testing.T) {
		informer := newInformer(fake.NewClientset(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "my-cm", Namespace: "argo"}}))
		assert.True(t, RunAndSync(t.Context(), informer, "test cache"))
		assert.Len(t, informer.GetStore().List(), 1)
	})
	t.Run("CtxDoneFirst", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		client := fake.NewClientset()
		client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			cancel()
			return true, nil, errors.New("unavailable")
		})
		informer := newInformer(client)
		assert.False(t, RunAndSync(ctx, informer, "test cache"))
		assert.False(t, informer.HasSynced())
	})
}
