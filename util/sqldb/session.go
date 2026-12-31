package sqldb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/upper/db/v4"
	"golang.org/x/sync/singleflight"
	"k8s.io/client-go/kubernetes"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// errSessionProxyClosed is returned once Close has been called.
var errSessionProxyClosed = errors.New("session proxy is closed")

// loginReconnectInterval is how long after a failed reconnect a rejected login
// may trigger another one. Without it, every operation would add a login attempt
// while the database and the secret disagree, for example midway through a rotation.
const loginReconnectInterval = 10 * time.Second

// SessionProxy is a wrapper for upperdb sessions that provides automatic reconnection
// on network failures and rejected logins through a With() method pattern.
type SessionProxy struct {
	// Connection configuration for reconnection
	kubectlConfig kubernetes.Interface
	namespace     string
	dbConfig      *config.DBConfig
	username      string
	password      string
	dbType        DBType

	// Current session and state
	sess   *liveSession
	mu     sync.RWMutex
	closed bool

	// reconnectFailedAt is when the last automatic reconnect failed, or zero if
	// it succeeded. Guarded by mu.
	reconnectFailedAt time.Time

	// Callers that fail on the same session share one automatic reconnect.
	reconnects singleflight.Group

	// Close closes closing, which stops automatic reconnects in progress.
	closing chan struct{}

	// Retry configuration
	maxRetries    int
	baseDelay     time.Duration
	maxDelay      time.Duration
	retryMultiple float64

	insideTransaction bool
}

// liveSession wraps a session with a reference count of the With callers
// using it. A reconnect or Close retires it instead of closing it directly,
// so it is only closed once the callers that took it have finished. Closing
// a session that is still in use makes the next statement on it panic.
type liveSession struct {
	sess      db.Session
	refs      atomic.Int32
	retired   atomic.Bool
	closeOnce sync.Once
}

// release drops a reference taken by acquire and closes the session if it
// was retired and this was the last reference.
func (l *liveSession) release() {
	l.refs.Add(-1)
	_ = l.tryClose()
}

// retire closes the session once every caller that took a reference has
// released it. It must only be called after the proxy no longer hands out
// the session, so no new references can appear. The close error is returned
// only when the session closes here: a deferred close on the last release
// has no caller left to report it to.
func (l *liveSession) retire() error {
	l.retired.Store(true)
	return l.tryClose()
}

// tryClose closes the session if it is retired and has no references left,
// and returns the close error when this call performs the close.
func (l *liveSession) tryClose() error {
	if l.retired.Load() && l.refs.Load() == 0 {
		var err error
		l.closeOnce.Do(func() {
			err = l.sess.Close()
		})
		return err
	}
	return nil
}

// SessionProxyConfig contains configuration for creating a SessionProxy
type SessionProxyConfig struct {
	KubectlConfig kubernetes.Interface
	Namespace     string
	DBConfig      config.DBConfig
	Username      string
	Password      string
	MaxRetries    int
	BaseDelay     time.Duration
	MaxDelay      time.Duration
}

func validateProxyParams(proxy *SessionProxy) error {
	if proxy.maxRetries < 0 {
		return fmt.Errorf("maxRetries cannot be less than 0")
	}
	if proxy.baseDelay < 0 {
		return fmt.Errorf("baseDelay cannot be less than 0")
	}
	if proxy.maxDelay < 0 {
		return fmt.Errorf("maxDelay cannot be less than 0")
	}
	if proxy.retryMultiple < 0 {
		return fmt.Errorf("retryMultiple cannot be less than 0")
	}
	return nil
}

// NewSessionProxy creates a new SessionProxy with the given configuration
func NewSessionProxy(ctx context.Context, config SessionProxyConfig) (*SessionProxy, error) {
	dbType := dbTypeFromConfig(&config.DBConfig)
	proxy := &SessionProxy{
		kubectlConfig: config.KubectlConfig,
		namespace:     config.Namespace,
		dbConfig:      &config.DBConfig,
		username:      config.Username,
		password:      config.Password,
		dbType:        dbType,
		maxRetries:    config.MaxRetries,
		baseDelay:     config.BaseDelay,
		maxDelay:      config.MaxDelay,
		retryMultiple: 2.0,
	}

	if config.DBConfig.DBReconnectConfig != nil {
		reconnectConfig := config.DBConfig.DBReconnectConfig
		proxy.maxRetries = reconnectConfig.MaxRetries
		proxy.baseDelay = time.Duration(reconnectConfig.BaseDelaySeconds) * time.Second
		proxy.maxDelay = time.Duration(reconnectConfig.MaxDelaySeconds) * time.Second
		proxy.retryMultiple = reconnectConfig.RetryMultiple
	}

	if err := validateProxyParams(proxy); err != nil {
		return nil, err
	}

	if proxy.maxRetries == 0 {
		proxy.maxRetries = 5
	}
	if proxy.baseDelay == 0 {
		proxy.baseDelay = 100 * time.Millisecond
	}
	if proxy.maxDelay == 0 {
		proxy.maxDelay = 30 * time.Second
	}

	// just trying to account for float funkiness
	// a value between 0 and 1 is (almost) always non-sensical, but we allow it
	if proxy.retryMultiple <= 0.000000001 {
		proxy.retryMultiple = 1.0
	}

	sess, err := proxy.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create initial database session: %w", err)
	}
	proxy.sess = &liveSession{sess: sess}

	return proxy, nil
}

// NewSessionProxyFromSession creates a SessionProxy from an existing session with credentials
func NewSessionProxyFromSession(sess db.Session, dbConfig *config.DBConfig, username, password string) *SessionProxy {
	return &SessionProxy{
		sess:          &liveSession{sess: sess},
		dbConfig:      dbConfig,
		username:      username,
		password:      password,
		dbType:        dbTypeFromConfig(dbConfig),
		maxRetries:    5,
		baseDelay:     100 * time.Millisecond,
		maxDelay:      30 * time.Second,
		retryMultiple: 2.0,
	}
}

// DBType returns the database type for this session proxy.
func (sp *SessionProxy) DBType() DBType {
	return sp.dbType
}

// TxWith runs a With transaction
func (sp *SessionProxy) TxWith(ctx context.Context, fn func(*SessionProxy) error, opts *sql.TxOptions) error {
	return sp.With(ctx, func(s db.Session) error {
		return s.TxContext(ctx, func(sess db.Session) error {
			newSp := &SessionProxy{
				kubectlConfig:     sp.kubectlConfig,
				namespace:         sp.namespace,
				dbConfig:          sp.dbConfig,
				username:          sp.username,
				password:          sp.password,
				dbType:            sp.dbType,
				sess:              &liveSession{sess: sess},
				maxRetries:        sp.maxRetries,
				baseDelay:         sp.baseDelay,
				maxDelay:          sp.maxDelay,
				retryMultiple:     sp.retryMultiple,
				insideTransaction: true,
			}

			return fn(newSp)
		}, opts)
	})
}

// dial opens and pings a new session without touching the current one.
func (sp *SessionProxy) dial(ctx context.Context) (db.Session, error) {
	var sess db.Session
	var err error

	switch {
	case sp.kubectlConfig != nil && sp.namespace != "" && sp.dbConfig != nil:
		// Use Kubernetes secrets for authentication
		sess, _, err = CreateDBSession(ctx, sp.kubectlConfig, sp.namespace, *sp.dbConfig)
	case sp.username != "" && sp.password != "" && sp.dbConfig != nil:
		// Use direct credentials
		sess, _, err = CreateDBSessionWithCreds(*sp.dbConfig, sp.username, sp.password)
	default:
		return nil, fmt.Errorf("insufficient authentication information provided")
	}

	if err != nil {
		return nil, err
	}

	err = sess.Ping()
	if err != nil {
		sess.Close()
		return nil, err
	}
	return sess, nil
}

func (sp *SessionProxy) isNetworkError(err error) bool {
	if err == nil {
		return false
	}

	// context.DeadlineExceeded satisfies net.Error with Timeout() == true, so
	// check for it before the pattern and net.Error checks below.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	// A login error can contain a username that matches a pattern below.
	if isLoginError(err) {
		return false
	}

	errStr := strings.ToLower(err.Error())

	if errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}

	// Common network error patterns
	networkErrors := []string{
		"connection refused",
		"connection reset",
		"connection lost",
		"connection closed",
		"network is unreachable",
		"no route to host",
		"timeout",
		"broken pipe",
		"connection timed out",
		"i/o timeout",
		"connection aborted",
		"connection dropped",
		"server closed the connection",
		"bad connection",
		"invalid connection",
		"connection is not available",
		"connection has been closed",
		"driver: bad connection",
	}

	for _, pattern := range networkErrors {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	// Check for specific error types
	if netErr, ok := errors.AsType[net.Error](err); ok {
		return netErr.Timeout()
	}

	// Check for driver.ErrBadConn
	if errors.Is(err, driver.ErrBadConn) {
		return true
	}

	// Check for sql.ErrConnDone
	if errors.Is(err, sql.ErrConnDone) {
		return true
	}

	return false
}

var (
	errNoSession = errors.New("no active session")

	// errReconnectRefused is the result of a shared reconnect that did not dial,
	// because its first caller had a rejected login and the last reconnect failed
	// too recently.
	errReconnectRefused = errors.New("reconnect refused after a recent failure")
)

// acquire returns the current session with a reference that keeps it open
// until release is called, so a reconnect cannot close it mid-statement.
func (sp *SessionProxy) acquire() (*liveSession, error) {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	if sp.closed {
		return nil, errSessionProxyClosed
	}
	if sp.sess == nil {
		return nil, errNoSession
	}
	sp.sess.refs.Add(1)
	return sp.sess, nil
}

// With executes fn with a db Session bound to ctx, so cancelling ctx cancels
// the running statement.
func (sp *SessionProxy) With(ctx context.Context, fn func(db.Session) error) error {
	logger := logging.RequireLoggerFromContext(ctx)
	sess, err := sp.acquire()
	if err != nil {
		if errors.Is(err, errSessionProxyClosed) {
			logger.Warn(ctx, errSessionProxyClosed.Error())
		}
		return err
	}

	err = func() error {
		defer sess.release()
		return fn(sess.sess.WithContext(ctx))
	}()
	if err == nil {
		return nil
	}

	// If the caller has given up, a new session would not help, or inside a tx do not retry
	if ctx.Err() != nil || !sp.shouldReconnect(err) || sp.insideTransaction {
		return err
	}

	if reconnectErr := sp.reconnectIfStale(ctx, sess, err); reconnectErr != nil {
		return fmt.Errorf("operation failed and reconnection failed: %w", reconnectErr)
	}

	sess, err = sp.acquire()
	if err != nil {
		return fmt.Errorf("no active session after reconnection")
	}
	defer sess.release()

	if retryErr := fn(sess.sess.WithContext(ctx)); retryErr != nil {
		return fmt.Errorf("operation failed after reconnection: %w", retryErr)
	}

	return nil
}

// shouldReconnect reports whether a new session could fix err. A rejected login
// counts because dialling reads the credentials from the secret again, while the
// current session's pool keeps using the ones it was opened with.
func (sp *SessionProxy) shouldReconnect(err error) bool {
	if sp.isNetworkError(err) {
		return true
	}
	if !isLoginError(err) {
		return false
	}
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	return time.Since(sp.reconnectFailedAt) >= loginReconnectInterval
}

// reconnectIfStale reconnects only if the current session is still the
// same one that produced cause. If another goroutine already
// reconnected (sp.sess != staleSess), this is a no-op.
//
// The reconnect runs outside sp.mu, so other callers keep using the current
// session meanwhile, and callers that fail on the same session share it. It is
// not tied to any caller's ctx: each caller waits for it only as long as its
// own ctx allows. Close stops it. A reconnect refused because of one caller's
// rejected login does not count for a caller whose own error allows one.
func (sp *SessionProxy) reconnectIfStale(ctx context.Context, staleSess *liveSession, cause error) error {
	sp.mu.Lock()
	closed, current := sp.closed, sp.sess
	if !closed && sp.closing == nil {
		sp.closing = make(chan struct{})
	}
	closing := sp.closing
	sp.mu.Unlock()
	if closed {
		return errSessionProxyClosed
	}
	if current != staleSess {
		return nil
	}
	reconnect := func() (any, error) {
		// Another reconnect may have failed since the caller checked.
		if !sp.shouldReconnect(cause) {
			return nil, errReconnectRefused
		}
		reconnectCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		go func() {
			select {
			case <-closing:
				cancel()
			case <-reconnectCtx.Done():
			}
		}()
		err := sp.replaceSession(reconnectCtx, staleSess)
		select {
		case <-closing:
			return nil, errSessionProxyClosed
		default:
			return nil, err
		}
	}
	for {
		select {
		case res := <-sp.reconnects.DoChan(fmt.Sprintf("%p", staleSess), reconnect):
			if !errors.Is(res.Err, errReconnectRefused) {
				return res.Err
			}
			if !sp.shouldReconnect(cause) {
				return cause
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// replaceSession dials a replacement for staleSess and swaps it in. The old
// session stays in place until then: its pool redials by itself, and closing
// it first would leave callers without a session if every attempt fails.
func (sp *SessionProxy) replaceSession(ctx context.Context, staleSess *liveSession) error {
	sp.mu.RLock()
	current := sp.sess
	sp.mu.RUnlock()
	if current != staleSess {
		// An earlier reconnect already replaced it.
		return nil
	}
	sess, err := sp.dialWithRetries(ctx)

	sp.mu.Lock()
	defer sp.mu.Unlock()
	if err != nil {
		// Do not limit a newer session because of this one's failure.
		if sp.sess == staleSess {
			sp.reconnectFailedAt = time.Now()
		}
		return err
	}
	if sp.closed {
		sess.Close()
		return errSessionProxyClosed
	}
	if sp.sess != staleSess {
		sess.Close()
		return nil
	}
	sp.sess = &liveSession{sess: sess}
	sp.reconnectFailedAt = time.Time{}
	if staleSess != nil {
		_ = staleSess.retire()
	}
	return nil
}

// Reconnect replaces the current session with a new one, reopening the proxy
// if it was closed.
func (sp *SessionProxy) Reconnect(ctx context.Context) error {
	sess, err := sp.dialWithRetries(ctx)
	if err != nil {
		return err
	}

	sp.mu.Lock()
	defer sp.mu.Unlock()
	old := sp.sess
	if sp.closed {
		sp.closing = nil
	}
	sp.sess, sp.closed = &liveSession{sess: sess}, false
	sp.reconnectFailedAt = time.Time{}
	if old != nil {
		_ = old.retire()
	}
	return nil
}

// dialWithRetries dials a new session, retrying network errors with linear backoff.
func (sp *SessionProxy) dialWithRetries(ctx context.Context) (db.Session, error) {
	logger := logging.RequireLoggerFromContext(ctx)

	var err error

	for attempt := 0; attempt <= sp.maxRetries; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var sess db.Session
		sess, err = sp.dial(ctx)
		if err == nil {
			logger.WithField("attempt_number", attempt).Info(ctx, "connected to database")
			return sess, nil
		}
		logger.WithField("attempt_number", attempt).Warn(ctx, "failed to connect to database")

		// If this is the last attempt, don't wait
		if attempt == sp.maxRetries || !sp.isNetworkError(err) {
			break
		}

		// Calculate delay for next retry with linear backoff
		delay := time.Duration(float64(sp.baseDelay) * float64(attempt+1) * sp.retryMultiple)
		delay = min(delay, sp.maxDelay)

		// Wait before retrying with context cancellation support
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	return nil, fmt.Errorf("reconnection failed after %d retries, last error: %w", sp.maxRetries, err)
}

// Session returns the underlying session bound to ctx. Use With() for operations that need reconnection.
// This method is provided for cases where you need direct access to the session,
// but it won't provide automatic reconnection.
func (sp *SessionProxy) Session(ctx context.Context) db.Session {
	sp.mu.RLock()
	defer sp.mu.RUnlock()
	if sp.sess == nil {
		return nil
	}
	return sp.sess.sess.WithContext(ctx)
}

// Close closes the session proxy and underlying session
func (sp *SessionProxy) Close() error {
	sp.mu.Lock()
	defer sp.mu.Unlock()

	if sp.closed {
		return nil
	}

	sp.closed = true
	if sp.closing != nil {
		close(sp.closing)
	}

	if sp.sess != nil {
		return sp.sess.retire()
	}

	return nil
}
