package sync

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/sqldb"
	syncdb "github.com/argoproj/argo-workflows/v4/util/sync/db"
)

// semaphoreFactory is a function that creates a semaphore for testing
type semaphoreFactory func(ctx context.Context, t *testing.T, name, namespace string, limit int, nextWorkflow NextWorkflow) (semaphore, *sqldb.SessionProxy, func())

// createTestInternalSemaphore creates an in-memory semaphore for testing
func createTestInternalSemaphore(ctx context.Context, t *testing.T, name, namespace string, limit int, nextWorkflow NextWorkflow) (semaphore, *sqldb.SessionProxy, func()) {
	t.Helper()
	sem, err := newInternalSemaphore(ctx, name, nextWorkflow, func(ctx context.Context, _ string) (int, error) { return limit, nil }, 0)
	require.NoError(t, err)
	return sem, nil, func() {}
}

// createTestDatabaseSemaphore creates a database-backed semaphore for testing, used elsewhere
func createTestDatabaseSemaphore(ctx context.Context, t *testing.T, name, namespace string, limit int, cacheTTL time.Duration, nextWorkflow NextWorkflow, dbType sqldb.DBType) (*databaseSemaphore, syncdb.Info, func()) {
	t.Helper()
	info, deferfunc, _, err := createTestDBSession(ctx, t, dbType)
	require.NoError(t, err)

	dbKey := fmt.Sprintf("%s/%s", namespace, name)
	_, err = info.SessionProxy.Session(ctx).SQL().Exec("INSERT INTO sync_limit (name, sizelimit) VALUES (?, ?)", dbKey, limit)
	require.NoError(t, err)

	s, err := newDatabaseSemaphore(ctx, name, dbKey, nextWorkflow, info, cacheTTL)
	require.NoError(t, err)
	require.NotNil(t, s)

	return s, info, deferfunc
}

// createTestDatabaseSemaphorePostgres creates a database-backed semaphore that conforms to the factory
func createTestDatabaseSemaphorePostgres(ctx context.Context, t *testing.T, name, namespace string, limit int, nextWorkflow NextWorkflow) (semaphore, *sqldb.SessionProxy, func()) {
	t.Helper()
	s, info, deferfunc := createTestDatabaseSemaphore(ctx, t, name, namespace, limit, 0, nextWorkflow, sqldb.Postgres)
	return s, info.SessionProxy, deferfunc
}

// createTestDatabaseSemaphoreMySQL creates a database-backed semaphore that conforms to the factory
func createTestDatabaseSemaphoreMySQL(ctx context.Context, t *testing.T, name, namespace string, limit int, nextWorkflow NextWorkflow) (semaphore, *sqldb.SessionProxy, func()) {
	t.Helper()
	s, info, deferfunc := createTestDatabaseSemaphore(ctx, t, name, namespace, limit, 0, nextWorkflow, sqldb.MySQL)
	return s, info.SessionProxy, deferfunc
}

// semaphoreFactories defines the available semaphore implementations for testing
var semaphoreFactories map[string]semaphoreFactory

// Don't test databases on windows as testcontainers don't work there
func init() {
	switch runtime.GOOS {
	case "windows":
		semaphoreFactories = map[string]semaphoreFactory{
			"InternalSemaphore": createTestInternalSemaphore,
		}
	default:
		semaphoreFactories = map[string]semaphoreFactory{
			"InternalSemaphore": createTestInternalSemaphore,
			"PostgresSemaphore": createTestDatabaseSemaphorePostgres,
			"MySQLSemaphore":    createTestDatabaseSemaphoreMySQL,
		}
	}
}

// TestIsSameWorkflowNodeKeys tests the isSameWorkflowNodeKeys function
func TestIsSameWorkflowNodeKeys(t *testing.T) {
	wfkey1 := "default/wf-1"
	wfkey2 := "default/wf-2"
	nodeWf1key1 := "default/wf-1/node-1"
	nodeWf1key2 := "default/wf-1/node-2"
	nodeWf2key1 := "default/wf-2/node-1"
	nodeWf2key2 := "default/wf-2/node-2"
	assert.True(t, isSameWorkflowNodeKeys(nodeWf1key1, nodeWf1key2))
	assert.True(t, isSameWorkflowNodeKeys(wfkey1, wfkey1))
	assert.False(t, isSameWorkflowNodeKeys(nodeWf1key1, nodeWf2key1))
	assert.False(t, isSameWorkflowNodeKeys(wfkey1, wfkey2))
	assert.True(t, isSameWorkflowNodeKeys(nodeWf2key1, nodeWf2key2))
	assert.False(t, isSameWorkflowNodeKeys("ns1/wf-1", "ns2/wf-1"))
	assert.False(t, isSameWorkflowNodeKeys("ns1/wf-1/node-1", "ns2/wf-1/node-2"))
}

// testTryAcquireSemaphore tests the tryAcquire method for one semaphore implementation
func testTryAcquireSemaphore(t *testing.T, factory semaphoreFactory) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	nextWorkflow := func(key string) {}

	s, sessionProxy, cleanup := factory(ctx, t, "bar", "default", 2, nextWorkflow)
	defer cleanup()

	now := time.Now()
	tx := sessionProxy
	require.NoError(t, s.addToQueue(ctx, "default/wf-01", 0, now))
	require.NoError(t, s.addToQueue(ctx, "default/wf-02", 0, now.Add(time.Second)))
	require.NoError(t, s.addToQueue(ctx, "default/wf-03", 0, now.Add(2*time.Second)))
	require.NoError(t, s.addToQueue(ctx, "default/wf-04", 0, now.Add(3*time.Second)))
	// verify only the first in line is allowed to acquired the semaphore
	var acquired bool
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-04", tx)
	assert.False(t, acquired)
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-03", tx)
	assert.False(t, acquired)
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-02", tx)
	assert.False(t, acquired)
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-01", tx)
	assert.True(t, acquired)
	// now that wf-01 obtained it, wf-02 can
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-02", tx)
	assert.True(t, acquired)
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-03", tx)
	assert.False(t, acquired)
	acquired, _, _ = s.tryAcquire(ctx, "default/wf-04", tx)
	assert.False(t, acquired)
}

// TestTryAcquireSemaphore runs the tryAcquire test for all semaphore implementations
func TestTryAcquireSemaphore(t *testing.T) {
	for name, factory := range semaphoreFactories {
		t.Run(name, func(t *testing.T) {
			testTryAcquireSemaphore(t, factory)
		})
	}
}

// testNotifyWaitersAcquire tests the notifyWaiters method for one semaphore implementation
func testNotifyWaitersAcquire(t *testing.T, factory semaphoreFactory) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	notified := make(map[string]bool)
	nextWorkflow := func(key string) {
		notified[key] = true
	}

	s, sessionProxy, cleanup := factory(ctx, t, "bar", "default", 3, nextWorkflow)
	defer cleanup()

	now := time.Now()
	// The ordering here is important and perhaps counterintuitive.
	require.NoError(t, s.addToQueue(ctx, "default/wf-04", 0, now.Add(3*time.Second)))
	require.NoError(t, s.addToQueue(ctx, "default/wf-02", 0, now.Add(time.Second)))
	require.NoError(t, s.addToQueue(ctx, "default/wf-01", 0, now))
	require.NoError(t, s.addToQueue(ctx, "default/wf-05", 0, now.Add(4*time.Second)))
	require.NoError(t, s.addToQueue(ctx, "default/wf-03", 0, now.Add(2*time.Second)))

	tx := sessionProxy
	acquired, _, _ := s.tryAcquire(ctx, "default/wf-01", tx)
	assert.True(t, acquired)

	assert.Len(t, notified, 2)
	assert.True(t, notified["default/wf-02"])
	assert.True(t, notified["default/wf-03"])
	assert.False(t, notified["default/wf-04"])
	assert.False(t, notified["default/wf-05"])

	notified = make(map[string]bool)
	released := s.release(ctx, "default/wf-01")
	assert.True(t, released)

	assert.Len(t, notified, 3)
	assert.True(t, notified["default/wf-02"])
	assert.True(t, notified["default/wf-03"])
	assert.True(t, notified["default/wf-04"])
	assert.False(t, notified["default/wf-05"])
}

// TestNotifyWaitersAcquire runs the notifyWaiters test for all semaphore implementations
func TestNotifyWaitersAcquire(t *testing.T) {
	for name, factory := range semaphoreFactories {
		t.Run(name, func(t *testing.T) {
			testNotifyWaitersAcquire(t, factory)
		})
	}
}

// testNotifyWorkflowFromTemplateSemaphore tests the template semaphore behavior for one semaphore` implementation
func testNotifyWorkflowFromTemplateSemaphore(t *testing.T, factory semaphoreFactory) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	notified := make(map[string]bool)
	nextWorkflow := func(key string) {
		notified[key] = true
	}

	s, sessionProxy, cleanup := factory(ctx, t, "bar", "foo", 2, nextWorkflow)
	defer cleanup()

	now := time.Now()
	require.NoError(t, s.addToQueue(ctx, "foo/wf-01/nodeid-123", 0, now))
	require.NoError(t, s.addToQueue(ctx, "foo/wf-02/nodeid-456", 0, now.Add(time.Second)))

	tx := sessionProxy
	acquired, _, _ := s.tryAcquire(ctx, "foo/wf-01/nodeid-123", tx)
	assert.True(t, acquired)

	assert.Len(t, notified, 1)
	assert.True(t, notified["foo/wf-02"])
}

// TestNotifyWorkflowFromTemplateSemaphore runs the template semaphore test for all implementations
func TestNotifyWorkflowFromTemplateSemaphore(t *testing.T) {
	for name, factory := range semaphoreFactories {
		t.Run(name, func(t *testing.T) {
			testNotifyWorkflowFromTemplateSemaphore(t, factory)
		})
	}
}

// testCheckAcquireNotifiesCorrectKeyForTemplateSemaphore verifies that when a non-front workflow
// calls checkAcquire, the front workflow is re-queued using the workflow-level key
// (namespace/workflow), not the raw template-level key (namespace/workflow/nodeid).
func testCheckAcquireNotifiesCorrectKeyForTemplateSemaphore(t *testing.T, factory semaphoreFactory) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	notified := make(map[string]bool)
	nextWorkflow := func(key string) {
		notified[key] = true
	}

	s, sessionProxy, cleanup := factory(ctx, t, "bar", "foo", 2, nextWorkflow)
	defer cleanup()

	now := time.Now()
	require.NoError(t, s.addToQueue(ctx, "foo/wf-01/node-aaa", 0, now))
	require.NoError(t, s.addToQueue(ctx, "foo/wf-02/node-bbb", 0, now.Add(time.Second)))

	tx := sessionProxy
	// wf-02 is not first in queue, so checkAcquire should notify the front (wf-01)
	// via nextWorkflow with the workflow-level key, not the template-level key
	acquired, _, _ := s.checkAcquire(ctx, "foo/wf-02/node-bbb", tx)
	assert.False(t, acquired)

	assert.True(t, notified["foo/wf-01"], "nextWorkflow should receive workflow key 'foo/wf-01', not template key 'foo/wf-01/node-aaa'")
	assert.False(t, notified["foo/wf-01/node-aaa"], "nextWorkflow should not receive raw template-level key")
}

// TestCheckAcquireNotifiesCorrectKeyForTemplateSemaphore runs the checkAcquire template key test for all implementations
func TestCheckAcquireNotifiesCorrectKeyForTemplateSemaphore(t *testing.T) {
	for name, factory := range semaphoreFactories {
		t.Run(name, func(t *testing.T) {
			testCheckAcquireNotifiesCorrectKeyForTemplateSemaphore(t, factory)
		})
	}
}

// testTryAcquireRemovesAcquiringKeyFromQueue is a regression test: checkAcquire lets a
// node acquire the lock while a sibling node of the same workflow is at the front of the
// pending queue. tryAcquire used to pop the front entry rather than the acquiring one, so
// the sibling was silently dropped from the queue - no later notifyWaiters iteration
// included it - while the acquiring node's own entry was left behind as a stale
// front-of-queue entry.
func testTryAcquireRemovesAcquiringKeyFromQueue(t *testing.T, factory semaphoreFactory) {
	t.Helper()
	ctx := logging.TestContext(t.Context())
	nextWorkflow := func(_ string) {}

	s, sessionProxy, cleanup := factory(ctx, t, "bar", "foo", 1, nextWorkflow)
	defer cleanup()

	now := time.Now()
	require.NoError(t, s.addToQueue(ctx, "foo/wf-01/node-aaa", 0, now))
	require.NoError(t, s.addToQueue(ctx, "foo/wf-01/node-bbb", 0, now.Add(time.Second)))
	require.NoError(t, s.addToQueue(ctx, "foo/wf-02/node-ccc", 0, now.Add(2*time.Second)))

	tx := sessionProxy
	// node-bbb isn't at the front, but node-aaa is and belongs to the same workflow,
	// so node-bbb is allowed to acquire.
	acquired, _, err := s.tryAcquire(ctx, "foo/wf-01/node-bbb", tx)
	require.NoError(t, err)
	require.True(t, acquired)

	// Only node-bbb's entry may be gone: node-aaa is still waiting for its turn.
	pending, err := s.getCurrentPending(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"foo/wf-01/node-aaa", "foo/wf-02/node-ccc"}, pending)

	s.release(ctx, "foo/wf-01/node-bbb")
	require.NoError(t, s.removeFromQueue(ctx, "foo/wf-01/node-bbb"))

	// node-aaa is still the front of the queue, so it takes the released lock.
	acquired, _, err = s.tryAcquire(ctx, "foo/wf-01/node-aaa", tx)
	require.NoError(t, err)
	assert.True(t, acquired, "node-aaa should still be queued and acquire the released lock")
}

// TestTryAcquireRemovesAcquiringKeyFromQueue runs the queue removal test for all implementations
func TestTryAcquireRemovesAcquiringKeyFromQueue(t *testing.T) {
	for name, factory := range semaphoreFactories {
		t.Run(name, func(t *testing.T) {
			testTryAcquireRemovesAcquiringKeyFromQueue(t, factory)
		})
	}
}

// TestInternalSemaphoreReleaseWithLimitFetchFailure is a regression test: a transient
// error fetching the ConfigMap limit during release() used to make getLimit return 0,
// which release() mistook for a downward resize — the holder was removed from the map
// but the weighted-semaphore slot was never freed, permanently leaking capacity until
// controller restart.
func TestInternalSemaphoreReleaseWithLimitFetchFailure(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	fail := false
	getter := func(_ context.Context, _ string) (int, error) {
		if fail {
			return 0, fmt.Errorf("transient apiserver error")
		}
		return 1, nil
	}
	nextWorkflow := func(_ string) {}

	// TTL 0 forces a live limit fetch on every getLimit call
	sem, err := newInternalSemaphore(ctx, "default/ConfigMap/my-config/workflow", nextWorkflow, getter, 0)
	require.NoError(t, err)

	require.NoError(t, sem.addToQueue(ctx, "default/wf-a", 0, time.Now()))
	acquired, _, err := sem.tryAcquire(ctx, "default/wf-a", nil)
	require.NoError(t, err)
	require.True(t, acquired, "wf-a should acquire the only slot")

	// The limit fetch fails transiently while wf-a releases.
	fail = true
	sem.release(ctx, "default/wf-a")
	fail = false

	holders, err := sem.getCurrentHolders(ctx)
	require.NoError(t, err)
	assert.Empty(t, holders)

	// wf-b must be able to acquire: limit is 1 and there are no holders.
	require.NoError(t, sem.addToQueue(ctx, "default/wf-b", 0, time.Now()))
	acquired, _, err = sem.tryAcquire(ctx, "default/wf-b", nil)
	require.NoError(t, err)
	assert.True(t, acquired, "wf-b should acquire the slot released by wf-a")
}

// TestNewSemaphoreWithZeroLimit is a regression test: newInternalSemaphore and
// newDatabaseSemaphore used to reject a successfully resolved limit of 0, treating it
// the same as a failure to resolve the limit at all. A limit of 0 is a valid initial
// state (e.g. an "approval gate" that stays closed until an operator raises it), so
// initialization must only fail when the limit genuinely can't be resolved.
func TestNewSemaphoreWithZeroLimit(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	nextWorkflow := func(_ string) {}

	t.Run("Internal", func(t *testing.T) {
		getter := func(_ context.Context, _ string) (int, error) { return 0, nil }
		sem, err := newInternalSemaphore(ctx, "default/ConfigMap/my-config/workflow", nextWorkflow, getter, 0)
		require.NoError(t, err)

		require.NoError(t, sem.addToQueue(ctx, "default/wf-a", 0, time.Now()))
		acquired, _, err := sem.tryAcquire(ctx, "default/wf-a", nil)
		require.NoError(t, err)
		assert.False(t, acquired, "no slots should be available while the limit is 0")
	})

	for _, dbType := range testDBTypes {
		t.Run("Database/"+string(dbType), func(t *testing.T) {
			sem, info, deferfunc := createTestDatabaseSemaphore(ctx, t, "my-database-sem", "default", 0, 0, nextWorkflow, dbType)
			defer deferfunc()

			require.NoError(t, sem.addToQueue(ctx, "default/wf-a", 0, time.Now()))
			acquired, _, err := sem.tryAcquire(ctx, "default/wf-a", info.SessionProxy)
			require.NoError(t, err)
			assert.False(t, acquired, "no slots should be available while the limit is 0")
		})
	}

	// The other side of the regression this test guards against: a limit that
	// genuinely can't be resolved must still fail initialization, not be silently
	// treated as a valid limit of 0.
	t.Run("Internal/MissingLimitFails", func(t *testing.T) {
		wantErr := errors.New("configmap my-config not found")
		getter := func(_ context.Context, _ string) (int, error) { return 0, wantErr }
		sem, err := newInternalSemaphore(ctx, "default/ConfigMap/my-config/workflow", nextWorkflow, getter, 0)
		require.Error(t, err)
		require.ErrorIs(t, err, wantErr)
		assert.Nil(t, sem)
	})

	for _, dbType := range testDBTypes {
		t.Run("Database/"+string(dbType)+"/MissingLimitFails", func(t *testing.T) {
			info, deferfunc, _, err := createTestDBSession(ctx, t, dbType)
			require.NoError(t, err)
			defer deferfunc()

			// Deliberately skip inserting a sync_limit row for this key, so the
			// limit lookup fails (no row found) and initialization must return an
			// error rather than treating the missing row as a limit of 0.
			dbKey := "default/missing-database-sem"
			sem, err := newDatabaseSemaphore(ctx, "missing-database-sem", dbKey, nextWorkflow, info, 0)
			require.Error(t, err)
			assert.Nil(t, sem)
		})
	}
}
