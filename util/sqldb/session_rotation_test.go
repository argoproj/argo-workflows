//go:build !windows

package sqldb

import (
	"context"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/upper/db/v4"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

// credentialRotation changes the credentials the database accepts from the
// previous ones to username and password.
type credentialRotation struct {
	name               string
	statements         []string
	username, password string
}

// databaseAdmin is a login that can change other users, and the statements it
// runs first to create the user argo1 with the password first.
type databaseAdmin struct {
	username, password string
	setup              []string
}

// testCredentialRotation applies each rotation in turn to one SessionProxy that
// reads its credentials from a secret. credentials is the part of cfg that refers
// to that secret.
func testCredentialRotation(ctx context.Context, t *testing.T, cfg config.DBConfig, credentials *config.DatabaseConfig, admin databaseAdmin, rotations []credentialRotation) {
	t.Helper()
	const namespace, secretName = "argo", "db-credentials"
	cfg.DBReconnectConfig = nil

	adminSession, _, err := CreateDBSessionWithCreds(cfg, admin.username, admin.password)
	require.NoError(t, err)
	t.Cleanup(func() { adminSession.Close() })
	exec := func(statements []string) {
		for _, statement := range statements {
			_, execErr := adminSession.SQL().Exec(statement)
			require.NoError(t, execErr, statement)
		}
	}
	exec(admin.setup)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
		Data:       map[string][]byte{"username": []byte("argo1"), "password": []byte("first")},
	}
	kube := fake.NewClientset(secret)
	selector := func(key string) corev1.SecretKeySelector {
		return corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secretName}, Key: key}
	}
	credentials.UsernameSecret, credentials.PasswordSecret = selector("username"), selector("password")

	proxy, err := NewSessionProxy(ctx, SessionProxyConfig{KubectlConfig: kube, Namespace: namespace, DBConfig: cfg})
	require.NoError(t, err)
	t.Cleanup(func() { proxy.Close() })

	query := func(s db.Session) error {
		row, queryErr := s.SQL().QueryRow("SELECT 1")
		if queryErr != nil {
			return queryErr
		}
		var value int
		return row.Scan(&value)
	}
	queryInTx := func() error {
		return proxy.TxWith(ctx, func(tx *SessionProxy) error { return tx.With(ctx, query) }, nil)
	}
	require.NoError(t, proxy.With(ctx, query))

	for _, rotation := range rotations {
		t.Run(rotation.name, func(t *testing.T) {
			exec(rotation.statements)
			// Open connections outlive a rotation. Keep none idle, so that the next
			// operation has to log in again.
			proxy.Session(ctx).SetMaxIdleConns(0)

			// The database changed first: the secret still has the old credentials.
			require.True(t, isLoginError(proxy.With(ctx, query)), "the database should reject the old credentials")

			secret.Data = map[string][]byte{"username": []byte(rotation.username), "password": []byte(rotation.password)}
			_, updateErr := kube.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
			require.NoError(t, updateErr)
			proxy.mu.Lock()
			proxy.reconnectFailedAt = time.Now().Add(-loginReconnectInterval)
			proxy.mu.Unlock()

			// The first operation after that succeeds, without a restart. The archive
			// uses transactions, so check that one can be the first too.
			require.NoError(t, queryInTx())
			require.NoError(t, proxy.With(ctx, query))
		})
	}

	// An explicit reconnect clears an earlier failure.
	proxy.mu.Lock()
	proxy.reconnectFailedAt = time.Now()
	proxy.mu.Unlock()
	require.NoError(t, proxy.Reconnect(ctx))
	require.True(t, proxy.shouldReconnect(&pq.Error{Code: pqerror.InvalidPassword}))
}

// Regression for #7575: rotating the database credentials must not need a restart.
func TestPostgresCredentialRotation(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	postgres, cfg, err := runPostgresContainer(ctx, t)
	testcontainers.CleanupContainer(t, postgres)
	require.NoError(t, err)

	testCredentialRotation(ctx, t, cfg, &cfg.PostgreSQL.DatabaseConfig,
		databaseAdmin{userName, password, []string{"CREATE ROLE argo1 LOGIN PASSWORD 'first'"}},
		[]credentialRotation{
			{"Password", []string{"ALTER ROLE argo1 PASSWORD 'second'"}, "argo1", "second"},
			{"Username", []string{"CREATE ROLE argo2 LOGIN PASSWORD 'third'", "ALTER ROLE argo1 NOLOGIN"}, "argo2", "third"},
		})
}

func TestMySQLCredentialRotation(t *testing.T) {
	for name, variant := range MySQLVariants {
		t.Run(name, func(t *testing.T) {
			ctx := logging.TestContext(t.Context())
			cfg := setupMySQLContainer(ctx, t, variant)
			testCredentialRotation(ctx, t, cfg, &cfg.MySQL.DatabaseConfig,
				databaseAdmin{"root", "argo", []string{"CREATE USER 'argo1'@'%' IDENTIFIED BY 'first'", "GRANT ALL ON argo.* TO 'argo1'@'%'"}},
				[]credentialRotation{
					{"Password", []string{"ALTER USER 'argo1'@'%' IDENTIFIED BY 'second'"}, "argo1", "second"},
					{"Username", []string{"CREATE USER 'argo2'@'%' IDENTIFIED BY 'third'", "GRANT ALL ON argo.* TO 'argo2'@'%'", "ALTER USER 'argo1'@'%' ACCOUNT LOCK"}, "argo2", "third"},
				})
		})
	}
}
