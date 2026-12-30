package v1alpha1

import (
	"encoding/json"
	"fmt"
	"testing"
)

// benchItems returns n map items shaped like a typical withItems/withParam
// entry.
func benchItems(n int) []Item {
	items := make([]Item, n)
	for i := range items {
		items[i] = Item{Value: json.RawMessage(fmt.Sprintf(`{"name":"item-%d","size":%d,"tags":["a","b"]}`, i, i))}
	}
	return items
}

// benchKinds is one item of each kind, as found in withItems.
var benchKinds = []struct {
	name  string
	value string
}{
	{"number", `42`},
	{"bool", `true`},
	{"string", `"hello world"`},
	{"map", `{"name":"item-1","size":12,"tags":["a","b"]}`},
	{"list", `["a","b",3]`},
}

// BenchmarkItem_DeepCopy copies a 1000-item withItems list, which
// Workflow.DeepCopy does for every DAG task and step that has one.
func BenchmarkItem_DeepCopy(b *testing.B) {
	in := benchItems(1000)
	b.ReportAllocs()
	for b.Loop() {
		out := make([]Item, len(in))
		for i := range in {
			in[i].DeepCopyInto(&out[i])
		}
	}
}

func BenchmarkItem_GetType(b *testing.B) {
	for _, k := range benchKinds {
		b.Run(k.name, func(b *testing.B) {
			item := Item{Value: json.RawMessage(k.value)}
			b.ReportAllocs()
			for b.Loop() {
				_ = item.GetType()
			}
		})
	}
}

func BenchmarkItem_String(b *testing.B) {
	for _, k := range benchKinds {
		b.Run(k.name, func(b *testing.B) {
			item := Item{Value: json.RawMessage(k.value)}
			b.ReportAllocs()
			for b.Loop() {
				_ = item.String()
			}
		})
	}
}

func BenchmarkItem_GetStrVal(b *testing.B) {
	item := Item{Value: json.RawMessage(`"hello world"`)}
	b.ReportAllocs()
	for b.Loop() {
		_ = item.GetStrVal()
	}
}

func BenchmarkItem_GetMapVal(b *testing.B) {
	item := Item{Value: json.RawMessage(`{"name":"item-1","size":12,"tags":["a","b"]}`)}
	b.ReportAllocs()
	for b.Loop() {
		_ = item.GetMapVal()
	}
}

func BenchmarkItem_GetListVal(b *testing.B) {
	item := Item{Value: json.RawMessage(`["a","b",3]`)}
	b.ReportAllocs()
	for b.Loop() {
		_ = item.GetListVal()
	}
}

// BenchmarkItem_Unmarshal decodes a 1000-item withParam value.
func BenchmarkItem_Unmarshal(b *testing.B) {
	data, err := json.Marshal(benchItems(1000))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		var items []Item
		if err := json.Unmarshal(data, &items); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkItem_Marshal encodes a 1000-item withItems list.
func BenchmarkItem_Marshal(b *testing.B) {
	items := benchItems(1000)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(items); err != nil {
			b.Fatal(err)
		}
	}
}
