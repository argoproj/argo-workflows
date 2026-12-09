package validate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestStrictActorTemplates(t *testing.T) {
	decode := func(s string) map[string]any {
		var m map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(s), &m))
		return m
	}
	t.Run("known fields", func(t *testing.T) {
		require.NoError(t, StrictActorTemplates(decode(`
spec:
  templates:
  - name: a
    retryStrategy: {limit: 1}
    actor: {key: s, image: busybox, command: [make]}
`)))
	})
	t.Run("unknown actor field", func(t *testing.T) {
		err := StrictActorTemplates(decode(`
spec:
  templates:
  - name: a
    actor: {key: s, image: busybox, order: strict}
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "templates.a: ")
		assert.Contains(t, err.Error(), `unknown field "order"`)
	})
	t.Run("unknown retryStrategy field", func(t *testing.T) {
		err := StrictActorTemplates(decode(`
spec:
  templates:
  - name: a
    retryStrategy: {limit: 1, restore: none}
    actor: {key: s, image: busybox}
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown field "restore"`)
	})
	t.Run("actorGC", func(t *testing.T) {
		require.NoError(t, StrictActorTemplates(decode(`
spec:
  actorGC: {strategy: Retain}
`)))
		err := StrictActorTemplates(decode(`
spec:
  actorGC: {strategy: Retain, maxRetained: 3}
`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.actorGC: ")
		assert.Contains(t, err.Error(), `unknown field "maxRetained"`)
	})
	t.Run("pod template is not checked", func(t *testing.T) {
		require.NoError(t, StrictActorTemplates(decode(`
spec:
  templates:
  - name: a
    container: {image: busybox, future: x}
`)))
	})
}
