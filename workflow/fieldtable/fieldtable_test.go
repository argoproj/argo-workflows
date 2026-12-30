package fieldtable

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// entry is a test classification: set fields are copied, or refused.
type entry struct {
	refused bool
	fields  map[string]entry
}

func (e entry) Nested() map[string]entry { return e.fields }

type inner struct {
	A string `json:"a"`
	B string `json:"b"`
}

type outer struct {
	Kept    string `json:"kept"`
	Refused *bool  `json:"refused,omitempty"`
	Nested  *inner `json:"nested,omitempty"`
	Inlined inner  `json:",inline"`
}

var table = map[string]entry{
	"Kept":    {},
	"Refused": {refused: true},
	"Nested":  {fields: map[string]entry{"A": {}, "B": {refused: true}}},
	"Inlined": {fields: map[string]entry{"A": {}, "B": {}}},
}

func walker() Walker[entry] {
	return Walker[entry]{
		Unclassified: func(typ reflect.Type, name string) error { return fmt.Errorf("%s.%s unclassified", typ, name) },
		Visit: func(path string, e entry, src, dst reflect.Value) error {
			if e.refused {
				if !IsUnset(src) {
					return fmt.Errorf("%s refused", path)
				}
				return nil
			}
			if dst.IsValid() {
				dst.Set(src)
			}
			return nil
		},
	}
}

func TestWalk(t *testing.T) {
	src := outer{Kept: "k", Refused: new(false), Nested: &inner{A: "a"}, Inlined: inner{A: "x", B: "y"}}
	var dst outer
	require.NoError(t, walker().Walk("root", table, reflect.ValueOf(src), reflect.ValueOf(&dst).Elem()))
	assert.Equal(t, outer{Kept: "k", Nested: &inner{A: "a"}, Inlined: inner{A: "x", B: "y"}}, dst, "a pointer to false is unset, and refused fields are not copied")

	dst = outer{}
	require.NoError(t, walker().Walk("root", table, reflect.ValueOf(outer{Nested: &inner{}}), reflect.ValueOf(&dst).Elem()))
	assert.Nil(t, dst.Nested, "a nested pointer is left nil when nothing in it is filled")

	src.Nested.B = "b"
	require.EqualError(t, walker().Walk("root", table, reflect.ValueOf(src), reflect.Value{}), "root.nested.b refused", "without a destination")
	src.Nested.B = ""
	src.Refused = new(true)
	require.EqualError(t, walker().Walk("", table, reflect.ValueOf(src), reflect.Value{}), "refused refused", "named from the root")

	partial := map[string]entry{"Kept": {}}
	require.EqualError(t, walker().Walk("", partial, reflect.ValueOf(outer{}), reflect.Value{}), "fieldtable.outer.Refused unclassified")
}

func TestIsUnset(t *testing.T) {
	for _, v := range []any{(*bool)(nil), new(false), []string{}, map[string]string{}, "", 0, inner{}} {
		assert.True(t, IsUnset(reflect.ValueOf(v)), "%#v", v)
	}
	for _, v := range []any{new(true), []string{""}, map[string]string{"": ""}, "a", 1, inner{A: "a"}} {
		assert.False(t, IsUnset(reflect.ValueOf(v)), "%#v", v)
	}
}

func TestProblems(t *testing.T) {
	broken := map[string]entry{
		"Kept":    {},
		"Refused": {fields: map[string]entry{}},
		"Nested":  {fields: map[string]entry{"A": {}}},
		"Gone":    {},
	}
	assert.Equal(t, []string{
		"fieldtable.inner.B is not classified",
		"fieldtable.outer has no field Gone",
		"fieldtable.outer.Inlined is not classified",
		"fieldtable.outer.Kept: checked",
		"fieldtable.outer.Refused has nested fields but is not a struct",
	}, Problems(reflect.TypeFor[outer](), broken, func(typ reflect.Type, sf reflect.StructField, e entry) string {
		if sf.Name == "Kept" {
			return fmt.Sprintf("%s.%s: checked", typ, sf.Name)
		}
		return ""
	}))
	assert.Empty(t, Problems(reflect.TypeFor[outer](), table, nil))
}
