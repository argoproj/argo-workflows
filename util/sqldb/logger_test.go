package sqldb

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestFailedQueryLogsThroughOurLogger checks that upper/db's log line for a
// failed query goes through our logger, at debug and without a stack, rather
// than to stdout through the standard library logger (#14905).
func TestFailedQueryLogsThroughOurLogger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("This test uses the Linux container image and therefore cannot be performed on the Windows platform")
	}

	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hook))
	cfg, cancel, err := setupPostgresContainer(ctx, t)
	require.NoError(t, err)
	defer cancel()

	proxy, err := NewSessionProxy(ctx, SessionProxyConfig{DBConfig: cfg, Username: userName, Password: password})
	require.NoError(t, err)
	defer func() { _ = proxy.Close() }()

	_, err = proxy.Session(ctx).SQL().Exec(`create table dup_key_test (id int primary key)`)
	require.NoError(t, err)
	_, err = proxy.Session(ctx).Collection("dup_key_test").Insert(map[string]int{"id": 1})
	require.NoError(t, err)
	hook.Reset()

	// The same insert again fails on the primary key, as the node offload
	// insert does when the same node status version is saved twice.
	_, err = proxy.Session(ctx).Collection("dup_key_test").Insert(map[string]int{"id": 1})
	require.Error(t, err)
	require.True(t, IsDuplicateKey(err), "expected a duplicate key error, got %v", err)

	var failed []logging.TestEntry
	for _, e := range hook.AllEntries() {
		if e.Msg == "Database query failed" {
			failed = append(failed, e)
		}
	}
	require.Len(t, failed, 1, "the failed insert should be logged once, through our logger")
	entry := failed[0]
	assert.Equal(t, logging.Debug, entry.Level)
	assert.Contains(t, strings.ToLower(entry.Fields["query"].(string)), "insert into")
	assert.Contains(t, entry.Fields["error"].(error).Error(), "duplicate key")
	for k, v := range entry.Fields {
		assert.NotContains(t, strings.ToLower(k), "stack")
		assert.NotContains(t, strings.ToLower(k), "arg")
		if s, ok := v.(string); ok {
			assert.NotContains(t, s, "Stack:")
		}
	}
}

func TestQueryLoggerLevels(t *testing.T) {
	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hook))
	useOurLoggerForQueries(ctx)
	logger := queryLogger{}

	logger.Print(&db.QueryStatus{RawQuery: "select\n  1", Err: db.ErrWarnSlowQuery})
	last := hook.LastEntry()
	require.NotNil(t, last)
	assert.Equal(t, logging.Warn, last.Level)
	assert.Equal(t, "Slow database query", last.Msg)
	assert.Equal(t, "select 1", last.Fields["query"])

	logger.Print(&db.QueryStatus{RawQuery: "select 1"})
	last = hook.LastEntry()
	assert.Equal(t, logging.Debug, last.Level)
	assert.Equal(t, "Database query", last.Msg)

	logger.Printf("something %s", "else")
	last = hook.LastEntry()
	assert.Equal(t, logging.Warn, last.Level)
	assert.Equal(t, "something else", last.Msg)
}

// TestQueryLogUsesTheQuerysLogger checks that a query is logged with the
// logger in its own context, not with the one from the last NewSessionProxy.
func TestQueryLogUsesTheQuerysLogger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("This test uses the Linux container image and therefore cannot be performed on the Windows platform")
	}

	hookA := logging.NewTestHook()
	ctxA := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hookA).WithField("proxy", "a"))
	hookB := logging.NewTestHook()
	ctxB := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hookB).WithField("proxy", "b"))
	cfg, cancel, err := setupPostgresContainer(ctxA, t)
	require.NoError(t, err)
	defer cancel()

	proxyA, err := NewSessionProxy(ctxA, SessionProxyConfig{DBConfig: cfg, Username: userName, Password: password})
	require.NoError(t, err)
	defer func() { _ = proxyA.Close() }()
	proxyB, err := NewSessionProxy(ctxB, SessionProxyConfig{DBConfig: cfg, Username: userName, Password: password})
	require.NoError(t, err)
	defer func() { _ = proxyB.Close() }()
	hookA.Reset()
	hookB.Reset()

	_, err = proxyA.Session(ctxA).SQL().Exec(`select * from no_such_table`)
	require.Error(t, err)

	var failed []logging.TestEntry
	for _, e := range hookA.AllEntries() {
		if e.Msg == "Database query failed" {
			failed = append(failed, e)
		}
	}
	require.Len(t, failed, 1, "proxy A's failed query should be logged with proxy A's logger")
	assert.Equal(t, "a", failed[0].Fields["proxy"])
	for _, e := range hookB.AllEntries() {
		assert.NotEqual(t, "Database query failed", e.Msg, "proxy A's failed query was logged with proxy B's logger")
	}
}

// TestFailedNewSessionProxyKeepsQueryLogger checks that a NewSessionProxy call
// that fails validation does not replace the fallback query logger.
func TestFailedNewSessionProxyKeepsQueryLogger(t *testing.T) {
	hookA := logging.NewTestHook()
	useOurLoggerForQueries(logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hookA)))
	hookB := logging.NewTestHook()
	ctxB := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hookB))

	_, err := NewSessionProxy(ctxB, SessionProxyConfig{MaxRetries: -1})
	require.Error(t, err)

	queryLogger{}.Printf("after a failed %s", "NewSessionProxy")
	require.NotNil(t, hookA.LastEntry())
	assert.Equal(t, "after a failed NewSessionProxy", hookA.LastEntry().Msg)
	assert.Empty(t, hookB.AllEntries())
}
