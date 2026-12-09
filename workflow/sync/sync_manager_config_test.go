package sync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestNewLockManagerWithoutDatabase(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	kube := fake.NewClientset()
	cacheSeconds := int64(30)

	syncManager, err := NewLockManager(ctx, kube, "", &config.SyncConfig{SemaphoreLimitCacheSeconds: &cacheSeconds},
		GetSyncLimitFunc(kube), func(key string) {}, WorkflowExistenceFunc, false)

	require.NoError(t, err)
	require.NotNil(t, syncManager)
	assert.Equal(t, 30*time.Second, syncManager.syncLimitCacheTTL)
	assert.Nil(t, syncManager.dbInfo.SessionProxy)
}
