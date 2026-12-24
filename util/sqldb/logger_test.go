package sqldb

import (
	"context"
	"errors"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// TestFailedQueryLogsThroughOurLogger checks that upper/db's log line for a
// failed query goes through the logger in the query's context, at debug and
// with nothing but the query, its duration and the error, rather than to
// stdout through the standard library logger (#14905).
func TestFailedQueryLogsThroughOurLogger(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("This test uses the Linux container image and therefore cannot be performed on the Windows platform")
	}

	proxyHook := logging.NewTestHook()
	proxyCtx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, proxyHook))
	cfg, cancel, err := setupPostgresContainer(proxyCtx, t)
	require.NoError(t, err)
	defer cancel()

	proxy, err := NewSessionProxy(proxyCtx, SessionProxyConfig{DBConfig: cfg, Username: userName, Password: password})
	require.NoError(t, err)
	defer func() { _ = proxy.Close() }()

	// The queries run with a different logger from the one the proxy was made with.
	hook := logging.NewTestHook()
	ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hook).WithField("caller", "query"))
	_, err = proxy.Session(ctx).SQL().Exec(`create table dup_key_test (id int primary key)`)
	require.NoError(t, err)
	_, err = proxy.Session(ctx).Collection("dup_key_test").Insert(map[string]int{"id": 1})
	require.NoError(t, err)
	hook.Reset()
	proxyHook.Reset()

	// The same insert again fails on the primary key, as the node offload
	// insert does when the same node status version is saved twice.
	_, err = proxy.Session(ctx).Collection("dup_key_test").Insert(map[string]int{"id": 1})
	require.Error(t, err)
	require.True(t, IsDuplicateKey(err), "expected a duplicate key error, got %v", err)

	entries := hook.AllEntries()
	require.Len(t, entries, 1, "the failed insert should be logged once, with the query's logger")
	entry := entries[0]
	assert.Equal(t, "Database query failed", entry.Msg)
	assert.Equal(t, logging.Debug, entry.Level)
	// Exactly these fields: any other could bring the arguments or the stack back.
	assert.ElementsMatch(t, []string{"caller", "query", "duration", logging.ErrorField}, slices.Collect(maps.Keys(entry.Fields)))
	assert.Equal(t, "query", entry.Fields["caller"])
	query, ok := entry.Fields["query"].(string)
	require.True(t, ok, "query should be a string, got %T", entry.Fields["query"])
	assert.Contains(t, strings.ToLower(query), "insert into")
	logged, ok := entry.Fields[logging.ErrorField].(error)
	require.True(t, ok, "error should be an error, got %T", entry.Fields[logging.ErrorField])
	assert.True(t, IsDuplicateKey(logged), "expected the duplicate key error, got %v", logged)
	assert.Empty(t, proxyHook.AllEntries(), "the query was logged with the proxy's logger")
}

func TestQueryLoggerLevels(t *testing.T) {
	start := time.Now()
	end := start.Add(250 * time.Millisecond)
	tests := []struct {
		name      string
		err       error
		wantLevel logging.Level
		wantMsg   string
	}{
		{"slow", db.ErrWarnSlowQuery, logging.Warn, "Slow database query"},
		{"failed", errors.New("boom"), logging.Debug, "Database query failed"},
		{"successful", nil, logging.Debug, "Database query"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := logging.NewTestHook()
			ctx := logging.WithLogger(t.Context(), logging.NewTestLogger(logging.Debug, logging.Text, hook))
			queryLogger{}.Print(&db.QueryStatus{RawQuery: "select\n  1", Err: tt.err, Start: start, End: end, Context: ctx})
			entries := hook.AllEntries()
			require.Len(t, entries, 1)
			assert.Equal(t, tt.wantLevel, entries[0].Level)
			assert.Equal(t, tt.wantMsg, entries[0].Msg)
			assert.Equal(t, "select 1", entries[0].Fields["query"])
			assert.Equal(t, 250*time.Millisecond, entries[0].Fields["duration"])
		})
	}

	// A query whose context carries no logger is not logged, and does not panic.
	t.Run("no logger in the context", func(t *testing.T) {
		assert.NotPanics(t, func() {
			queryLogger{}.Print(&db.QueryStatus{RawQuery: "select 1", Err: errors.New("boom")})
			queryLogger{}.Print(&db.QueryStatus{RawQuery: "select 1", Err: errors.New("boom"), Context: context.Background()})
		})
	})
}
