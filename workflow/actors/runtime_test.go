package actors

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	errorsutil "github.com/argoproj/argo-workflows/v4/util/errors"
	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestTransient(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	cause := errors.New("ResourceExhausted: no worker has room for the actor")
	err := fmt.Errorf("start actor: %w", Transient(cause))

	assert.True(t, IsTransient(err))
	assert.True(t, errorsutil.IsTransientErr(ctx, err), "the controller's requeueIfTransientErr must see it")
	require.ErrorIs(t, err, cause)
	assert.Equal(t, "start actor: ResourceExhausted: no worker has room for the actor", err.Error())

	require.NoError(t, Transient(nil))
	assert.False(t, IsTransient(nil))
	assert.False(t, IsTransient(ErrNotFound))
	assert.False(t, errorsutil.IsTransientErr(ctx, ErrNotFound))
}

func TestAgentHost(t *testing.T) {
	assert.Equal(t, "a1b2.argo-agents.team-a.svc.cluster.local", AgentHost("a1b2", "team-a", "cluster.local"))
}
