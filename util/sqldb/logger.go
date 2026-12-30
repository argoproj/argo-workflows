package sqldb

import (
	"errors"

	"github.com/upper/db/v4"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// upper/db logs every failed or slow query with the standard library logger,
// straight to stdout and with a stack trace, whatever our log level and format
// are (#14905). queryLogger sends those lines through our logger instead.
func init() {
	db.LC().SetLogger(queryLogger{})
}

// queryLogger implements upper/db's db.Logger on top of our logger.
type queryLogger struct{}

// Print is how upper/db logs a query: one *db.QueryStatus argument. The query
// is logged with the logger in its own context, which SessionProxy.With and
// Session bind. The arguments, which can be a whole node status, and the stack
// are left out.
func (queryLogger) Print(v ...any) {
	if len(v) != 1 {
		return
	}
	status, ok := v[0].(*db.QueryStatus)
	if !ok || status.Context == nil {
		return
	}
	logger := logging.GetLoggerFromContextOrNil(status.Context)
	if logger == nil {
		return
	}
	logger = logger.WithFields(logging.Fields{
		"query":    status.Query(),
		"duration": status.End.Sub(status.Start),
	})
	switch {
	case errors.Is(status.Err, db.ErrWarnSlowQuery):
		logger.Warn(status.Context, "Slow database query")
	case status.Err != nil:
		// The error is also returned to the caller, which decides whether it
		// matters. Some are expected, like a duplicate key on the node offload
		// insert, so this is only logged at debug.
		logger.WithError(status.Err).Debug(status.Context, "Database query failed")
	default:
		// upper/db only passes successful queries on when UPPER_DB_LOG=DEBUG.
		logger.Debug(status.Context, "Database query")
	}
}

// The rest of db.Logger. upper/db only ever calls Print.
func (queryLogger) Printf(string, ...any) {}
func (queryLogger) Fatal(...any)          {}
func (queryLogger) Fatalf(string, ...any) {}
func (queryLogger) Panic(...any)          {}
func (queryLogger) Panicf(string, ...any) {}
