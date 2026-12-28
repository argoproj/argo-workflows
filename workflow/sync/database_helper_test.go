package sync

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	testcontainers "github.com/testcontainers/testcontainers-go"
	testmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/argoproj/argo-workflows/v4/config"
	"github.com/argoproj/argo-workflows/v4/util/sqldb"
	syncdb "github.com/argoproj/argo-workflows/v4/util/sync/db"
)

const (
	testDBName = `sync`
	// An administrator on both servers, as newDatabase creates databases: root is built in on
	// MySQL, and the Postgres image creates the configured user as a superuser. So these tests
	// do not check which permissions the sync queries and migrations need.
	testDBUser     = `root`
	testDBPassword = `pass`
)

// testDBServer is a database server shared by every test in this binary. Tests
// must not stop, overload or reconfigure it.
type testDBServer struct {
	setup     func(ctx context.Context, t *testing.T) (config.SyncConfig, func() error, error)
	terminate func() error
	cfg       config.SyncConfig
	databases int
}

var testDBServers = map[sqldb.DBType]*testDBServer{
	sqldb.Postgres: {setup: setupPostgresContainer},
	sqldb.MySQL:    {setup: setupMySQLContainer},
}

// TestMain removes the shared database containers once all tests have run. If
// the binary dies before that, the testcontainers reaper removes them.
func TestMain(m *testing.M) {
	code := m.Run()
	for dbType, server := range testDBServers {
		if server.terminate == nil {
			continue
		}
		if err := server.terminate(); err != nil {
			fmt.Fprintf(os.Stderr, "failed to terminate %s container: %s\n", dbType, err)
		}
	}
	os.Exit(code)
}

// newDatabase creates an empty database and returns the config to reach it. The
// first call starts the server; if that fails, the next call tries again.
func (s *testDBServer) newDatabase(ctx context.Context, t *testing.T) (config.SyncConfig, error) {
	t.Helper()

	if s.terminate == nil {
		cfg, terminate, err := s.setup(ctx, t)
		if err != nil {
			return config.SyncConfig{}, err
		}
		s.cfg, s.terminate = cfg, terminate
	}

	s.databases++
	name := fmt.Sprintf("%s%d", testDBName, s.databases)
	cfg := s.cfg
	if s.cfg.MySQL != nil {
		mysqlCfg := *s.cfg.MySQL
		mysqlCfg.Database = name
		cfg.MySQL = &mysqlCfg
	} else {
		postgresCfg := *s.cfg.PostgreSQL
		postgresCfg.Database = name
		cfg.PostgreSQL = &postgresCfg
	}

	admin, _, err := sqldb.CreateDBSessionWithCreds(s.cfg.DBConfig, testDBUser, testDBPassword)
	if err != nil {
		return config.SyncConfig{}, err
	}
	defer admin.Close()
	if _, err := admin.WithContext(ctx).SQL().Exec("CREATE DATABASE " + name); err != nil {
		return config.SyncConfig{}, err
	}
	return cfg, nil
}

// createTestDBSession creates a new database in the shared server of the given type, migrates it,
// marks the controller as alive in it, and returns a session to it
func createTestDBSession(ctx context.Context, t *testing.T, dbType sqldb.DBType) (syncdb.Info, func(), config.SyncConfig, error) {
	t.Helper()

	cfg, err := testDBServers[dbType].newDatabase(ctx, t)
	if err != nil {
		t.Fatalf("failed to create database: %s", err)
	}

	// Create SessionProxy instead of raw Session
	sessionProxy, err := sqldb.NewSessionProxy(ctx, sqldb.SessionProxyConfig{
		DBConfig:   cfg.DBConfig,
		Username:   testDBUser,
		Password:   testDBPassword,
		MaxRetries: 5,
		BaseDelay:  100 * time.Millisecond,
		MaxDelay:   30 * time.Second,
	})
	if err != nil {
		return syncdb.Info{}, func() {}, cfg, err
	}

	info := syncdb.Info{
		Config:       syncdb.ConfigFromConfig(&cfg),
		SessionProxy: sessionProxy,
	}
	require.NotNil(t, info.SessionProxy, "failed to create database session proxy")
	deferfn := func() {
		info.SessionProxy.Close()
	}

	info.Migrate(ctx)
	require.NotNil(t, info.SessionProxy, "failed to migrate database")

	// Mark this controller as alive immediately
	_, err = info.SessionProxy.Session(ctx).Collection(info.Config.ControllerTable).
		Insert(&syncdb.ControllerHealthRecord{
			Controller: info.Config.ControllerName,
			Time:       time.Now(),
		})
	if err != nil {
		info.SessionProxy.Close()
		return info, deferfn, cfg, err
	}

	return info, deferfn, cfg, nil
}

// setupPostgresContainer sets up a Postgres test container and returns the config and the function that removes it
func setupPostgresContainer(ctx context.Context, t *testing.T) (config.SyncConfig, func() error, error) {
	postgresContainer, err := testpostgres.Run(ctx,
		"postgres:17.4-alpine",
		testpostgres.WithDatabase(testDBName),
		testpostgres.WithUsername(testDBUser),
		testpostgres.WithPassword(testDBPassword),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(15*time.Second)),
	)
	if err != nil {
		return config.SyncConfig{}, nil, err
	}

	host, err := postgresContainer.Host(ctx)
	require.NoError(t, err)
	portS, err := postgresContainer.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	port, err := strconv.Atoi(portS.Port())
	require.NoError(t, err)

	cfg := config.SyncConfig{
		ControllerName: "test1",
		DBConfig: config.DBConfig{
			PostgreSQL: &config.PostgreSQLConfig{
				DatabaseConfig: config.DatabaseConfig{
					Database: testDBName,
					Host:     host,
					Port:     port,
				},
			},
		},
	}

	return cfg, func() error { return testcontainers.TerminateContainer(postgresContainer) }, nil
}

// setupMySQLContainer sets up a MySQL test container and returns the config and the function that removes it
func setupMySQLContainer(ctx context.Context, t *testing.T) (config.SyncConfig, func() error, error) {
	mysqlContainer, err := testmysql.Run(ctx,
		"mysql:8.4.5",
		testmysql.WithDatabase(testDBName),
		testmysql.WithUsername(testDBUser),
		testmysql.WithPassword(testDBPassword),
	)
	if err != nil {
		return config.SyncConfig{}, nil, err
	}

	host, err := mysqlContainer.Host(ctx)
	require.NoError(t, err)
	portS, err := mysqlContainer.MappedPort(ctx, "3306/tcp")
	require.NoError(t, err)
	port, err := strconv.Atoi(portS.Port())
	require.NoError(t, err)

	cfg := config.SyncConfig{
		ControllerName: "test1",
		DBConfig: config.DBConfig{
			MySQL: &config.MySQLConfig{
				DatabaseConfig: config.DatabaseConfig{
					Database: testDBName,
					Host:     host,
					Port:     port,
				},
			},
		},
	}

	return cfg, func() error { return testcontainers.TerminateContainer(mysqlContainer) }, nil
}
