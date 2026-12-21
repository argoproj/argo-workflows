//go:build api

package e2e

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-workflows/v4/test/e2e/fixtures"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/util/sqldb"
)

// The controller must archive, and the Argo Server must read the archive, after
// the database password is rotated, without either of them restarting (#7575).
func (s *ArgoServerSuite) TestDatabaseCredentialRotation() {
	if s.Config.Persistence == nil {
		s.T().Skip("persistence is not enabled")
	}
	ctx := logging.TestContext(s.T().Context())
	dbConfig := s.Config.Persistence.DBConfig
	admin, _, err := sqldb.CreateDBSession(ctx, s.KubeClient, fixtures.Namespace, dbConfig)
	s.Require().NoError(err)
	defer admin.Close()
	// Stay on the connection that is already logged in: a new one would need the
	// password that is current at that point.
	admin.SetMaxOpenConns(1)

	var passwordSecret corev1.SecretKeySelector
	var setPassword, otherConnections, terminate string
	if dbConfig.PostgreSQL != nil {
		passwordSecret = dbConfig.PostgreSQL.PasswordSecret
		setPassword = "ALTER USER CURRENT_USER PASSWORD '%s'"
		otherConnections = "SELECT pid AS id FROM pg_stat_activity WHERE usename = current_user AND pid <> pg_backend_pid()"
		terminate = "SELECT pg_terminate_backend(%d)"
	} else {
		passwordSecret = dbConfig.MySQL.PasswordSecret
		setPassword = "ALTER USER USER() IDENTIFIED BY '%s'"
		otherConnections = "SELECT id FROM information_schema.processlist WHERE user = SUBSTRING_INDEX(USER(), '@', 1) AND id <> CONNECTION_ID()"
		terminate = "KILL %d"
	}

	secrets := s.KubeClient.CoreV1().Secrets(fixtures.Namespace)
	secret, err := secrets.Get(ctx, passwordSecret.Name, metav1.GetOptions{})
	s.Require().NoError(err)
	originalPassword := string(secret.Data[passwordSecret.Key])

	rotate := func(password string) {
		_, execErr := admin.SQL().Exec(fmt.Sprintf(setPassword, password))
		s.Require().NoError(execErr)
		secret.Data[passwordSecret.Key] = []byte(password)
		secret, execErr = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		s.Require().NoError(execErr)

		// Open connections outlive a rotation, so close them to force new logins.
		rows, queryErr := admin.SQL().Query(otherConnections)
		s.Require().NoError(queryErr)
		var connections []struct {
			ID int64 `db:"id"`
		}
		s.Require().NoError(admin.SQL().NewIterator(rows).All(&connections))
		for _, connection := range connections {
			// It may have closed by itself in the meantime.
			_, _ = admin.SQL().Exec(fmt.Sprintf(terminate, connection.ID))
		}
	}
	// The other tests share this database.
	defer func() { rotate(originalPassword) }()
	rotate("rotated")

	// A suspend node completes without a pod.
	wf := s.e().POST("/api/v1/workflows/" + fixtures.Namespace).
		WithBytes([]byte(`{
  "workflow": {
    "metadata": {
      "generateName": "db-credential-rotation-",
      "labels": {"workflows.argoproj.io/test": "db-credential-rotation"}
    },
    "spec": {
      "entrypoint": "main",
      "templates": [{"name": "main", "suspend": {"duration": "1s"}}]
    }
  }
}`)).
		Expect().Status(200).JSON()
	name := wf.Path("$.metadata.name").NotNull().String().Raw()
	uid := wf.Path("$.metadata.uid").NotNull().String().Raw()

	s.Given().When().
		WaitForWorkflow(fixtures.ToBeArchived, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	s.e().GET("/api/v1/archived-workflows/{uid}", uid).
		Expect().Status(200).
		JSON().Path("$.metadata.name").IsEqual(name)
}
