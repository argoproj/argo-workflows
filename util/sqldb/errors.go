package sqldb

import (
	"errors"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
)

// IsDuplicateKey reports a unique-key violation without depending on server language.
func IsDuplicateKey(err error) bool {
	return pq.As(err, "23505") != nil || errors.Is(err, &mysql.MySQLError{Number: 1062})
}

// IsTransientError reports database errors for which an idempotent statement can be retried.
func IsTransientError(err error) bool {
	if p := pq.As(err); p != nil {
		return p.Code.Class() == "08" || p.Code.Class() == "40" || p.Code == "57P01" || p.Code == "57P02" || p.Code == "57P03" || p.Code == "53300"
	}
	if m, ok := errors.AsType[*mysql.MySQLError](err); ok {
		switch m.Number {
		case 1040, 1053, 1205, 1213, 2006, 2013:
			return true
		}
	}
	return false
}

// mysqlErLockDeadlock is ER_LOCK_DEADLOCK: the transaction was chosen as the
// deadlock victim and rolled back. go-sql-driver/mysql exports no error-number
// constants. ER_LOCK_WAIT_TIMEOUT (1205) is deliberately not treated as a
// conflict: it only rolls back the statement, not the transaction, and it
// signals a held-too-long lock rather than a retryable ordering conflict.
const mysqlErLockDeadlock = 1213

// IsSerializationConflict reports whether err is a transaction conflict
// reported by the database driver itself: PostgreSQL serialization_failure
// (40001) or deadlock_detected (40P01), or MySQL ER_LOCK_DEADLOCK (1213).
// These are the errors where the database aborted the transaction because of
// concurrent activity and the whole transaction can safely be retried.
func IsSerializationConflict(err error) bool {
	if pq.As(err, pqerror.TRSerializationFailure, pqerror.TRDeadlockDetected) != nil {
		return true
	}
	return errors.Is(err, &mysql.MySQLError{Number: mysqlErLockDeadlock})
}

// MySQL and MariaDB errors for a login rejected because of a wrong or removed
// user or password (ER_ACCESS_DENIED_ERROR) or a locked account
// (ER_ACCOUNT_HAS_BEEN_LOCKED, which has a different number in each).
const (
	mysqlErAccessDenied    = 1045
	mysqlErAccountLocked   = 3118
	mariadbErAccountLocked = 4151
)

// isLoginError reports whether the database rejected the credentials while
// opening a connection, so no statement was run on that connection.
func isLoginError(err error) bool {
	if pq.As(err, pqerror.InvalidPassword, pqerror.InvalidAuthorizationSpecification) != nil {
		return true
	}
	return errors.Is(err, &mysql.MySQLError{Number: mysqlErAccessDenied}) ||
		errors.Is(err, &mysql.MySQLError{Number: mysqlErAccountLocked}) ||
		errors.Is(err, &mysql.MySQLError{Number: mariadbErAccountLocked})
}
