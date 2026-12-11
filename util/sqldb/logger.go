package sqldb

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// upper/db logs every failed or slow query with the standard library logger,
// straight to stdout and with a stack trace, whatever our log level and format
// are (#14905). queryLogger sends those lines through our logger instead.
var (
	queryLogTarget     atomic.Pointer[logging.Logger]
	installQueryLogger sync.Once
)

// useOurLoggerForQueries makes upper/db log through our logger. A query is
// logged with the logger in its own context; the logger in ctx is only the
// fallback for lines that carry no context. upper/db keeps its logger in a
// global that it reads without a lock, so it is only set once; later calls
// just swap the fallback.
func useOurLoggerForQueries(ctx context.Context) {
	logger := logging.RequireLoggerFromContext(ctx)
	queryLogTarget.Store(&logger)
	installQueryLogger.Do(func() {
		db.LC().SetLogger(queryLogger{})
	})
}

// queryLogger implements upper/db's db.Logger on top of our logger.
type queryLogger struct{}

func (queryLogger) logger() logging.Logger {
	return *queryLogTarget.Load()
}

// Print is how upper/db logs a query: one *db.QueryStatus argument.
func (q queryLogger) Print(v ...any) {
	if len(v) == 1 {
		if status, ok := v[0].(*db.QueryStatus); ok {
			q.logQuery(status)
			return
		}
	}
	q.logger().Warn(context.Background(), fmt.Sprint(v...))
}

func (q queryLogger) Printf(format string, v ...any) {
	q.logger().Warn(context.Background(), fmt.Sprintf(format, v...))
}

func (q queryLogger) Fatal(v ...any) {
	q.logger().WithPanic().Error(context.Background(), fmt.Sprint(v...))
}

func (q queryLogger) Fatalf(format string, v ...any) {
	q.logger().WithPanic().Error(context.Background(), fmt.Sprintf(format, v...))
}

func (q queryLogger) Panic(v ...any) {
	q.logger().WithPanic().Error(context.Background(), fmt.Sprint(v...))
}

func (q queryLogger) Panicf(format string, v ...any) {
	q.logger().WithPanic().Error(context.Background(), fmt.Sprintf(format, v...))
}

// logQuery logs the query text and how long it took. It leaves out the
// arguments, which can be a whole node status, and the stack.
func (q queryLogger) logQuery(status *db.QueryStatus) {
	ctx := status.Context
	if ctx == nil {
		ctx = context.Background()
	}
	logger := logging.GetLoggerFromContextOrNil(ctx)
	if logger == nil {
		logger = q.logger()
	}
	logger = logger.WithFields(logging.Fields{
		"query":    status.Query(),
		"duration": status.End.Sub(status.Start),
	})
	switch {
	case errors.Is(status.Err, db.ErrWarnSlowQuery):
		logger.Warn(ctx, "Slow database query")
	case status.Err != nil:
		// The error is also returned to the caller, which decides whether it
		// matters. Some are expected, like a duplicate key on the node offload
		// insert, so this is only logged at debug.
		logger.WithError(status.Err).Debug(ctx, "Database query failed")
	default:
		logger.Debug(ctx, "Database query")
	}
}
