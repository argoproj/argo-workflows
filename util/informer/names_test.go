package informer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-workflows/v4/util/logging"
)

func TestNamesReserve(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	names := &Names{}

	reserved := names.Reserve(ctx, "test_names_reserve")
	require.NotNil(t, reserved)
	t.Cleanup(reserved.Release)
	assert.Equal(t, "test_names_reserve", reserved.Name())
	assert.Nil(t, names.Reserve(ctx, "test_names_reserve"), "a duplicate is refused")
}

func TestNilNames(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	var names *Names
	assert.Nil(t, names.Reserve(ctx, "test_nil_names"))
	reserved := (&Names{}).Reserve(ctx, "test_nil_names")
	require.NotNil(t, reserved, "a nil Names reserves nothing")
	reserved.Release()
}
