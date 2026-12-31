package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

type lifecycleSessionStub struct {
	db.Session
	closeCalls int
	txContext  func(context.Context, func(db.Session) error, *sql.TxOptions) error
}

func (s *lifecycleSessionStub) Close() error {
	s.closeCalls++
	return nil
}

// With binds the session to the caller's context before running fn. Return the
// same stub so the tests can still compare session identity.
func (s *lifecycleSessionStub) WithContext(context.Context) db.Session {
	return s
}

func (s *lifecycleSessionStub) TxContext(ctx context.Context, fn func(db.Session) error, opts *sql.TxOptions) error {
	return s.txContext(ctx, fn, opts)
}

func TestSessionProxyCloseRejectsAutomaticReconnect(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	sess := &lifecycleSessionStub{}
	proxy := &SessionProxy{sess: &liveSession{sess: sess}}

	require.NoError(t, proxy.Close())
	require.NoError(t, proxy.Close())

	err := proxy.With(ctx, func(db.Session) error {
		t.Error("operation ran after explicit Close")
		return nil
	})
	require.ErrorIs(t, err, errSessionProxyClosed)

	// An operation that failed before Close must not reopen the proxy later.
	err = proxy.reconnectIfStale(ctx, proxy.sess, io.EOF)
	require.ErrorIs(t, err, errSessionProxyClosed)
	assert.Equal(t, 1, sess.closeCalls)
}

func TestSessionProxyFailedReconnectKeepsProxyOpen(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	sess := &lifecycleSessionStub{}
	// Missing credentials fail immediately, without a database or retry delays.
	proxy := &SessionProxy{sess: &liveSession{sess: sess}}

	require.ErrorContains(t, proxy.Reconnect(ctx), "insufficient authentication information")

	// The proxy stays open with the old session, whose pool redials by itself.
	calls := 0
	require.NoError(t, proxy.With(ctx, func(current db.Session) error {
		calls++
		assert.Same(t, sess, current)
		return nil
	}))
	assert.Equal(t, 1, calls)

	// A later operation that fails with a network error tries to reconnect again.
	err := proxy.With(ctx, func(db.Session) error { return io.ErrUnexpectedEOF })
	require.ErrorContains(t, err, "insufficient authentication information")
	assert.Zero(t, sess.closeCalls, "a failed reconnect must not close the old session")
}

// droppingDatabase listens like a database that accepts and drops every
// connection, so each dial is counted and fails with a network error.
func droppingDatabase(t *testing.T) (config.DBConfig, *atomic.Int32) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	dials := &atomic.Int32{}
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			dials.Add(1)
			conn.Close()
		}
	}()
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return config.DBConfig{PostgreSQL: &config.PostgreSQLConfig{
		DatabaseConfig: config.DatabaseConfig{Database: "argo", Host: host, Port: port},
	}}, dials
}

// While the database is down, callers that fail on the same session must share
// one reconnect instead of each running a full retry budget in turn.
func TestSessionProxyFailedReconnectIsShared(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cfg, dials := droppingDatabase(t)
	proxy := &SessionProxy{
		sess:     &liveSession{sess: &lifecycleSessionStub{}},
		dbConfig: &cfg, username: "argo", password: "argo",
		maxRetries: 2, baseDelay: 50 * time.Millisecond, maxDelay: 50 * time.Millisecond, retryMultiple: 1,
	}

	start := time.Now()
	require.Error(t, proxy.Reconnect(ctx))
	budgetDials, budgetTime := dials.Swap(0), time.Since(start)

	const callers = 5
	errs := make(chan error, callers)
	start = time.Now()
	for range callers {
		go func() { errs <- proxy.With(ctx, func(db.Session) error { return io.ErrUnexpectedEOF }) }()
	}
	for range callers {
		require.ErrorContains(t, <-errs, "reconnection failed")
	}
	assert.Equal(t, budgetDials, dials.Load(), "queued callers should share one reconnect")
	assert.Less(t, time.Since(start), 2*budgetTime+100*time.Millisecond)
}

// A reconnect in progress must not hold up callers that do not need it, and a
// caller that joins it stops waiting when its own ctx ends.
func TestSessionProxyReconnectDoesNotBlockOtherCallers(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	// A database that accepts connections but never answers keeps the reconnect
	// busy until connect_timeout, however the platform reports the failure.
	sl := newSilentListener(t)
	host, port := sl.hostPort(t)
	cfg := config.DBConfig{
		PostgreSQL: &config.PostgreSQLConfig{
			DatabaseConfig: config.DatabaseConfig{Database: "argo", Host: host, Port: port},
		},
		ConnectionTimeoutSeconds: 1,
	}
	sess := &lifecycleSessionStub{}
	proxy := &SessionProxy{sess: &liveSession{sess: sess}, dbConfig: &cfg, username: "argo", password: "argo", retryMultiple: 1}

	reconnectDone := make(chan error, 1)
	go func() {
		reconnectDone <- proxy.With(ctx, func(db.Session) error { return io.ErrUnexpectedEOF })
	}()
	require.Eventually(t, func() bool {
		sl.mu.Lock()
		defer sl.mu.Unlock()
		return len(sl.conns) > 0
	}, 5*time.Second, time.Millisecond)

	start := time.Now()
	assert.Same(t, sess, proxy.Session(ctx), "Session() must not wait for the reconnect")
	require.NoError(t, proxy.With(ctx, func(current db.Session) error {
		assert.Same(t, sess, current)
		return nil
	}), "an operation that works must not wait for the reconnect")

	shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	err := proxy.With(shortCtx, func(db.Session) error { return io.ErrUnexpectedEOF })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 400*time.Millisecond, "callers must not wait for the whole retry budget")

	require.ErrorContains(t, <-reconnectDone, "reconnection failed")
	assert.Zero(t, sess.closeCalls, "a failed reconnect must not close the old session")
}

// Until the secret has the new credentials every operation fails to log in, and
// those failures must not each add a reconnect.
func TestSessionProxyLoginErrorsLimitReconnects(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cfg, dials := droppingDatabase(t)
	sess := &lifecycleSessionStub{}
	proxy := &SessionProxy{sess: &liveSession{sess: sess}, dbConfig: &cfg, username: "argo", password: "argo", retryMultiple: 1}
	loginErr := &pq.Error{Code: pqerror.InvalidPassword}
	rejected := func(db.Session) error { return loginErr }

	require.ErrorContains(t, proxy.With(ctx, rejected), "reconnection failed")
	dialsPerReconnect := dials.Load()
	require.Positive(t, dialsPerReconnect)

	require.ErrorIs(t, proxy.With(ctx, rejected), loginErr)
	assert.Equal(t, dialsPerReconnect, dials.Load(), "a rejected login must not reconnect again right away")

	require.ErrorIs(t, proxy.reconnectIfStale(ctx, proxy.sess, loginErr), loginErr)
	assert.Equal(t, dialsPerReconnect, dials.Load(), "nor when the reconnect failed after the caller checked")

	require.ErrorContains(t, proxy.With(ctx, func(db.Session) error { return io.ErrUnexpectedEOF }), "reconnection failed")
	assert.Equal(t, 2*dialsPerReconnect, dials.Load(), "network errors are not limited")

	proxy.mu.Lock()
	proxy.reconnectFailedAt = time.Now().Add(-loginReconnectInterval)
	proxy.mu.Unlock()
	require.ErrorContains(t, proxy.With(ctx, rejected), "reconnection failed")
	assert.Equal(t, 3*dialsPerReconnect, dials.Load(), "a rejected login reconnects again after the interval")
	assert.Zero(t, sess.closeCalls, "a failed reconnect must not close the old session")
}

func silentDatabase(t *testing.T) (config.DBConfig, func() int) {
	t.Helper()
	sl := newSilentListener(t)
	host, port := sl.hostPort(t)
	cfg := config.DBConfig{
		PostgreSQL: &config.PostgreSQLConfig{
			DatabaseConfig: config.DatabaseConfig{Database: "argo", Host: host, Port: port},
		},
		ConnectionTimeoutSeconds: 1,
	}
	return cfg, func() int {
		sl.mu.Lock()
		defer sl.mu.Unlock()
		return len(sl.conns)
	}
}

func TestSessionProxyCloseStopsAutomaticReconnect(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cfg, dials := silentDatabase(t)
	proxy := &SessionProxy{
		sess:     &liveSession{sess: &lifecycleSessionStub{}},
		dbConfig: &cfg, username: "argo", password: "argo",
		maxRetries: 20, baseDelay: 50 * time.Millisecond, maxDelay: 50 * time.Millisecond, retryMultiple: 1,
	}

	reconnectDone := make(chan error, 1)
	go func() {
		reconnectDone <- proxy.With(ctx, func(db.Session) error { return io.ErrUnexpectedEOF })
	}()
	require.Eventually(t, func() bool { return dials() > 0 }, 5*time.Second, time.Millisecond)

	require.NoError(t, proxy.Close())
	select {
	case err := <-reconnectDone:
		require.ErrorIs(t, err, errSessionProxyClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("the reconnect continued after Close")
	}
}

// A caller that fails on a newer session must not join a reconnect that was
// started for an older one.
func TestSessionProxyReconnectIsPerStaleSession(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cfg, dials := silentDatabase(t)
	first := &liveSession{sess: &lifecycleSessionStub{}}
	second := &liveSession{sess: &lifecycleSessionStub{}}
	proxy := &SessionProxy{sess: first, dbConfig: &cfg, username: "argo", password: "argo", retryMultiple: 1}

	require.Error(t, proxy.Reconnect(ctx))
	dialsPerReconnect := dials()

	errs := make(chan error, 2)
	go func() { errs <- proxy.reconnectIfStale(ctx, first, io.EOF) }()
	require.Eventually(t, func() bool { return dials() > dialsPerReconnect }, 5*time.Second, time.Millisecond)

	proxy.mu.Lock()
	proxy.sess = second
	proxy.mu.Unlock()
	go func() { errs <- proxy.reconnectIfStale(ctx, second, io.EOF) }()

	require.Error(t, <-errs)
	require.Error(t, <-errs)
	assert.Equal(t, 3*dialsPerReconnect, dials(), "each stale session needs its own reconnect")
}

// A reconnect that fails after its session was replaced must not limit
// reconnects for the replacement.
func TestSessionProxyStaleReconnectFailureDoesNotLimitReplacement(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cfg, dials := silentDatabase(t)
	first := &liveSession{sess: &lifecycleSessionStub{}}
	proxy := &SessionProxy{sess: first, dbConfig: &cfg, username: "argo", password: "argo", retryMultiple: 1}

	reconnectErr := make(chan error, 1)
	go func() { reconnectErr <- proxy.reconnectIfStale(ctx, first, io.EOF) }()
	require.Eventually(t, func() bool { return dials() > 0 }, 5*time.Second, time.Millisecond)

	proxy.mu.Lock()
	proxy.sess = &liveSession{sess: &lifecycleSessionStub{}}
	proxy.mu.Unlock()

	require.Error(t, <-reconnectErr)
	assert.True(t, proxy.shouldReconnect(&pq.Error{Code: pqerror.InvalidPassword}))
}

// pausedLoginError is a rejected login that pauses the first check of what kind
// of error it is, until resume is closed.
type pausedLoginError struct {
	checking, resume chan struct{}
	once             sync.Once
}

func (e *pausedLoginError) Error() string { return "rejected login" }

func (e *pausedLoginError) Unwrap() error {
	e.once.Do(func() {
		close(e.checking)
		<-e.resume
	})
	return &pq.Error{Code: pqerror.InvalidPassword}
}

// A reconnect refused because of a rejected login must not fail a caller with a
// network error that was waiting for it: that caller may still reconnect.
func TestSessionProxyRefusedLoginReconnectDoesNotFailNetworkCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := logging.TestContext(t.Context())
		// Without credentials, a dial fails with an error of its own.
		stale := &liveSession{sess: &lifecycleSessionStub{}}
		proxy := &SessionProxy{sess: stale, reconnectFailedAt: time.Now()}

		loginError := &pausedLoginError{checking: make(chan struct{}), resume: make(chan struct{})}
		loginResult, networkResult := make(chan error, 1), make(chan error, 1)
		go func() { loginResult <- proxy.reconnectIfStale(ctx, stale, loginError) }()
		<-loginError.checking
		go func() { networkResult <- proxy.reconnectIfStale(ctx, stale, io.EOF) }()
		synctest.Wait() // The network caller now waits for the login caller's reconnect.
		close(loginError.resume)

		require.ErrorIs(t, <-loginResult, loginError)
		require.ErrorContains(t, <-networkResult, "insufficient authentication information provided")
	})
}

func TestSessionProxyFailedExplicitReconnectPreservesClose(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	sess := &lifecycleSessionStub{}
	proxy := &SessionProxy{sess: &liveSession{sess: sess}}
	require.NoError(t, proxy.Close())

	// Explicit Reconnect may reopen a closed proxy, but only after connecting.
	require.ErrorContains(t, proxy.Reconnect(ctx), "insufficient authentication information")
	err := proxy.With(ctx, func(db.Session) error {
		t.Error("operation ran after a failed explicit reopen")
		return nil
	})
	require.ErrorIs(t, err, errSessionProxyClosed)
	assert.Equal(t, 1, sess.closeCalls)
}

func TestSessionProxyStaleReconnectPreservesReplacement(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	stale := &lifecycleSessionStub{}
	replacement := &lifecycleSessionStub{}
	proxy := &SessionProxy{sess: &liveSession{sess: replacement}}

	require.NoError(t, proxy.reconnectIfStale(ctx, &liveSession{sess: stale}, io.EOF))
	calls := 0
	require.NoError(t, proxy.With(ctx, func(sess db.Session) error {
		calls++
		assert.Same(t, replacement, sess)
		return nil
	}))
	assert.Equal(t, 1, calls)
	assert.Zero(t, replacement.closeCalls)
	assert.Zero(t, stale.closeCalls)
}

func TestSessionProxyWithDoesNotReplayNonRetryableOperation(t *testing.T) {
	for _, tt := range []struct {
		name              string
		operationErr      error
		insideTransaction bool
	}{
		{name: "non-network error", operationErr: errors.New("constraint violation")},
		{name: "network error inside transaction", operationErr: io.EOF, insideTransaction: true},
		{name: "login error inside transaction", operationErr: &pq.Error{Code: pqerror.InvalidPassword}, insideTransaction: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			sess := &lifecycleSessionStub{}
			proxy := &SessionProxy{sess: &liveSession{sess: sess}, insideTransaction: tt.insideTransaction}
			calls := 0

			err := proxy.With(ctx, func(current db.Session) error {
				calls++
				assert.Same(t, sess, current)
				return tt.operationErr
			})
			require.ErrorIs(t, err, tt.operationErr)
			assert.Equal(t, 1, calls)
			assert.Zero(t, sess.closeCalls)
		})
	}
}

func TestSessionProxyTransactionWithoutSessionDoesNotReconnect(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	proxy := &SessionProxy{insideTransaction: true}

	err := proxy.With(ctx, func(db.Session) error {
		t.Error("operation ran without a transaction session")
		return nil
	})
	require.ErrorContains(t, err, "no active session")
	require.NotContains(t, err.Error(), "authentication")
}

func TestSessionProxyTransactionDoesNotInheritConcurrentClose(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	txSession := &lifecycleSessionStub{}
	transactionStarted := make(chan struct{})
	continueTransaction := make(chan struct{})
	sess := &lifecycleSessionStub{
		txContext: func(_ context.Context, fn func(db.Session) error, _ *sql.TxOptions) error {
			close(transactionStarted)
			<-continueTransaction
			return fn(txSession)
		},
	}
	proxy := &SessionProxy{sess: &liveSession{sess: sess}}
	done := make(chan error, 1)
	calls := 0
	go func() {
		done <- proxy.TxWith(ctx, func(tx *SessionProxy) error {
			return tx.With(ctx, func(current db.Session) error {
				calls++
				assert.Same(t, txSession, current)
				return nil
			})
		}, nil)
	}()

	<-transactionStarted
	closeErr := proxy.Close()
	close(continueTransaction)
	require.NoError(t, closeErr)
	require.NoError(t, <-done)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, sess.closeCalls)
	assert.Zero(t, txSession.closeCalls)
}
