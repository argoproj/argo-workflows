//go:build !windows

package controller

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/argoproj/argo-workflows/v4/config"
	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	fakewfclientset "github.com/argoproj/argo-workflows/v4/pkg/client/clientset/versioned/fake"
	sqldbtest "github.com/argoproj/argo-workflows/v4/test/util/sqldb"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	"github.com/argoproj/argo-workflows/v4/workflow/sync"
)

// A Running workflow whose database mutex hold is gone at startup is failed by
// initManagers. Once that is saved it is completed, so nothing ever removes it
// from the throttler: it must not be counted as running, or it holds a
// parallelism slot for good. If the save fails it is still running and must
// keep its slot, as must a failed workflow that still needs artifact cleanup.
func TestInitManagersStaleHoldParallelism(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	dbCfg := sqldbtest.Postgres(ctx, t)

	for name, tt := range map[string]struct {
		saveFails     bool
		artifactGC    bool
		otherAdmitted bool
	}{
		"Saved":           {saveFails: false, otherAdmitted: true},
		"SaveFailed":      {saveFails: true, otherAdmitted: false},
		"SavedArtifactGC": {saveFails: false, artifactGC: true, otherAdmitted: false},
	} {
		t.Run(name, func(t *testing.T) {
			cancel, controller := newController(ctx, func(c *WorkflowController) {
				c.Config.Parallelism = 1
				c.namespace = "default"
			})
			defer cancel()

			_, err := controller.kubeclientset.CoreV1().Secrets(controller.namespace).Create(ctx, &apiv1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "sync-db"},
				Data:       map[string][]byte{"username": []byte(sqldbtest.Username), "password": []byte(sqldbtest.Password)},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
			pgCfg := *dbCfg.PostgreSQL
			pgCfg.UsernameSecret = apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "sync-db"}, Key: "username"}
			pgCfg.PasswordSecret = apiv1.SecretKeySelector{LocalObjectReference: apiv1.LocalObjectReference{Name: "sync-db"}, Key: "password"}
			syncCfg := &config.SyncConfig{ControllerName: "test-" + name, DBConfig: config.DBConfig{PostgreSQL: &pgCfg}}
			controller.syncManager, err = sync.NewLockManager(ctx, controller.kubeclientset, controller.namespace, syncCfg, getSyncLimitFunc(ctx, controller.kubeclientset), func(string) {}, workflowExistenceFunc, true)
			require.NoError(t, err)

			// The workflow records a hold on a database mutex that the database
			// does not have, as when the hold expired while no controller ran.
			wf := wfv1.MustUnmarshalWorkflow(`
metadata:
  name: stale-wf
  namespace: default
  labels:
    workflows.argoproj.io/phase: Running
spec:
  entrypoint: main
  templates:
    - name: main
      container:
        image: my-image
status:
  phase: Running
  synchronization:
    mutex:
      holding:
        - mutex: default/Database/my-mutex
          holder: default/stale-wf
`)
			if tt.artifactGC {
				wf.Finalizers = []string{common.FinalizerArtifactGC}
			}
			_, err = controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Create(ctx, wf, metav1.CreateOptions{})
			require.NoError(t, err)
			if tt.saveFails {
				controller.wfclientset.(*fakewfclientset.Clientset).PrependReactor("update", "workflows", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("connection reset by peer")
				})
			}

			controller.throttler = controller.newThrottler()
			require.NoError(t, controller.initManagers(ctx))

			saved, err := controller.wfclientset.ArgoprojV1alpha1().Workflows("default").Get(ctx, "stale-wf", metav1.GetOptions{})
			require.NoError(t, err)
			if tt.saveFails {
				require.Equal(t, wfv1.WorkflowRunning, saved.Status.Phase)
			} else {
				require.Equal(t, wfv1.WorkflowFailed, saved.Status.Phase)
			}

			// With parallelism 1, another workflow is admitted only if the stale
			// workflow does not hold the slot.
			controller.throttler.Add("default/other-wf", 0, time.Now())
			assert.Equal(t, tt.otherAdmitted, controller.throttler.Admit("default/other-wf"))
		})
	}
}
