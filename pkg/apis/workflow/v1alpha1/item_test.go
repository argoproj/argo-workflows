package v1alpha1

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestItem(t *testing.T) {
	for data, expectedType := range map[string]Type{
		"0":                               Number,
		"3.141":                           Number,
		"true":                            Bool,
		"\"hello\"":                       String,
		"\"hell%test%o\"":                 String,
		"{\"val\":\"123\"}":               Map,
		"[\"1\",\"2\",\"3\",\"4\",\"5\"]": List,
	} {
		t.Run(fmt.Sprintf("%v", expectedType), func(t *testing.T) {
			t.Run("Item", func(t *testing.T) {
				runItemTest(t, data, expectedType)
			})
		})
	}
}

func runItemTest(t *testing.T, data string, expectedType Type) {
	itm, err := ParseItem(data)
	require.NoError(t, err)
	assert.Equal(t, expectedType, itm.GetType())
	jsonBytes, err := json.Marshal(itm)
	require.NoError(t, err)
	assert.JSONEq(t, data, string(jsonBytes), "marshalling is symmetric")
	if strings.HasPrefix(data, `"`) {
		assert.Equal(t, data, fmt.Sprintf("\"%v\"", itm))
		assert.Equal(t, data, fmt.Sprintf("\"%s\"", itm))
	} else {
		assert.Equal(t, data, fmt.Sprintf("%v", itm))
		assert.Equal(t, data, fmt.Sprintf("%s", itm))
	}
}

func TestItem_GetMapVal(t *testing.T) {
	item := Item{}
	MustUnmarshal([]byte(`{"foo":"bar"}`), &item)
	val := item.GetMapVal()
	assert.Equal(t, map[string]Item{"foo": {Value: []byte(`"bar"`)}}, val)
}

func TestItem_GetListVal(t *testing.T) {
	item := Item{}
	MustUnmarshal([]byte(`["foo"]`), &item)
	val := item.GetListVal()
	assert.Equal(t, []Item{{Value: []byte(`"foo"`)}}, val)
}

func TestItem_GetStrVal(t *testing.T) {
	item := Item{}
	MustUnmarshal([]byte(`"foo"`), &item)
	val := item.GetStrVal()
	assert.Equal(t, "foo", val)
}

var testItemStringTable = []struct {
	name   string
	origin any
	str    string
}{
	{"json-string", []string{`{"foo": "bar"}`}, `["{\"foo\": \"bar\"}"]`},
	{"flaw-string", "<&>", `<&>`},
	{"array", []int{1, 2, 3}, "[1,2,3]"},
	{"flaw-array", []string{"<&>"}, `["<&>"]`},
	{"flaw-map", map[string]string{"foo": "<&>"}, `{"foo":"<&>"}`},
	{"number", 1.1, "1.1"},
}

func TestItem_String(t *testing.T) {
	for _, s := range testItemStringTable {
		t.Run(s.name, func(t *testing.T) {
			bytes, _ := json.Marshal(s.origin)
			var i Item
			MustUnmarshal(bytes, &i)
			assert.Equal(t, s.str, i.String())
		})
	}
}

// itemCorpus is a set of raw Item values covering every Item type and the
// awkward cases: whitespace, HTML and JS escaping, invalid UTF-8, lone
// surrogates, duplicate keys, out-of-range numbers, and values that are not
// valid JSON at all (which can reach Item through protobuf or Go code).
var itemCorpus = []string{
	"", " ", "\n",
	"0", "-1", "42", "+5", "007", "1.0", "3.141", ".5", "5.", "1e3", "1E3", "-0",
	"123456789012345678901234567890", "1e308", "1e400", "-1e400", "1e-400",
	"NaN", "inf", "-Infinity", "0x10", "1_000", " 1", "1 ", "1\n", "-", "abc",
	"true", "false", "TRUE", "True", "t", "F", " true", "yes",
	"null", " null ", "nullx", "nil",
	`"hello"`, `"1"`, `"true"`, `""`, `"abc`, `"a" "b"`, `"hello world"`,
	`"<&>"`, "\"\xe2\x80\xa8\xe2\x80\xa9\"", "\"\\u003c\"", `"\\u003c"`, "\"\\u0041\"", `"\/"`, `"tab\there"`,
	"\"café \U0001F600\"", "\"\xff\"", `"\ud800"`, ` "padded" `,
	`[]`, `[1,2]`, ` [1, 2] `, "[\n  1,\n  2\n]", `[1,`, `[1] [2]`, `[1e400]`, `[2e308]`, `[1E308]`,
	`[null]`, `[{"a":1}]`, "[\"\xff\"]", `["\ud800"]`, `[true,false,1e5]`, `["<b>"]`,
	`{}`, `{"a":1}`, ` {"a" : 1} `, `{"a":1e400}`, `{"a":`, `{"a":1}x`, `{"a":1,"a":2}`,
	"{\"\xff\":1}", `{"a":[1e400]}`, `{"a":"1e400"}`, `{"e":1}`, `{"b":2,"a":1}`,
	`{"name":"item-1","size":12,"tags":["a","b"],"nested":{"x":1.50,"y":null}}`,
	`{"html":"<&>","js":"` + "\xe2\x80\xa8" + `"}`, `{ "k" : [ 1 , { "n" : "v" } ] }`,
	`["a\"1e400"]`, `{"k\\":1e400}`, `[-1e400]`, `[1.5e-400]`,
	"[" + strings.Repeat("9", 308) + "]", "[" + strings.Repeat("9", 309) + "]",
	"[0." + strings.Repeat("9", 400) + "]",
}

// TestItem_GetType records how GetType classifies each value, including the
// surprising cases callers depend on: null is a List, padded scalars and
// out-of-range numbers are Strings, and Go's ParseBool/ParseFloat spellings
// (TRUE, t, NaN, inf, +5) are accepted even though they are not JSON.
func TestItem_GetType(t *testing.T) {
	tests := []struct {
		value string
		want  Type
	}{
		{"", String}, {" ", String}, {"\n", String},
		{"0", Number}, {"-1", Number}, {"42", Number}, {"+5", Number}, {"007", Number},
		{"1.0", Number}, {"3.141", Number}, {".5", Number}, {"5.", Number}, {"1e3", Number},
		{"1E3", Number}, {"-0", Number}, {"123456789012345678901234567890", Number},
		{"1e308", Number}, {"1e400", String}, {"-1e400", String}, {"1e-400", Number},
		{"NaN", Number}, {"inf", Number}, {"-Infinity", Number}, {"0x10", String},
		{"1_000", Number}, {" 1", String}, {"1 ", String}, {"1\n", String}, {"-", String}, {"abc", String},
		{"true", Bool}, {"false", Bool}, {"TRUE", Bool}, {"True", Bool}, {"t", Bool}, {"F", Bool},
		{" true", String}, {"yes", String},
		{"null", List}, {" null ", List}, {"nullx", String}, {"nil", String},
		{`"hello"`, String}, {`"1"`, String}, {`"true"`, String}, {`""`, String},
		{`"abc`, String}, {`"a" "b"`, String}, {"\"\xff\"", String}, {` "padded" `, String},
		{`[]`, List}, {`[1,2]`, List}, {` [1, 2] `, List}, {"[\n  1,\n  2\n]", List},
		{`[1,`, String}, {`[1] [2]`, String}, {`[1e400]`, String}, {`[2e308]`, String},
		{`[1E308]`, List}, {`[null]`, List}, {`[{"a":1}]`, List}, {"[\"\xff\"]", List},
		{`["\ud800"]`, List}, {`[true,false,1e5]`, List},
		{`{}`, Map}, {`{"a":1}`, Map}, {` {"a" : 1} `, Map}, {`{"a":1e400}`, String},
		{`{"a":`, String}, {`{"a":1}x`, String}, {`{"a":1,"a":2}`, Map}, {"{\"\xff\":1}", Map},
		{`{"a":[1e400]}`, String}, {`{"a":"1e400"}`, Map}, {`{"e":1}`, Map},
		{`["a\"1e400"]`, List}, {`{"k\\":1e400}`, String}, {`[-1e400]`, String}, {`[1.5e-400]`, List},
		{"[" + strings.Repeat("9", 308) + "]", List}, {"[" + strings.Repeat("9", 309) + "]", String},
		{"[0." + strings.Repeat("9", 400) + "]", List},
	}
	for _, tt := range tests {
		t.Run(strconv.Quote(tt.value), func(t *testing.T) {
			item := Item{Value: json.RawMessage(tt.value)}
			assert.Equal(t, tt.want, item.GetType())
		})
	}
	t.Run("nil", func(t *testing.T) {
		assert.Equal(t, String, (&Item{}).GetType())
	})
}

// TestItem_DeepCopy records what DeepCopy produces. It has always been a
// json.Marshal round trip, so the copy is the value as json.Marshal writes
// it: compacted, with <, >, &, U+2028 and U+2029 escaped, and nil as null.
// Invalid JSON panics.
func TestItem_DeepCopy(t *testing.T) {
	tests := []struct {
		name  string
		value json.RawMessage
		want  string
	}{
		{"nil", nil, "null"},
		{"number", json.RawMessage(`1.50`), `1.50`},
		{"big int", json.RawMessage(`123456789012345678901234567890`), `123456789012345678901234567890`},
		{"string", json.RawMessage(`"hello world"`), `"hello world"`},
		{"escapes kept", json.RawMessage("\"\\u0041\\/\""), "\"\\u0041\\/\""},
		{"unicode", json.RawMessage("\"café\""), "\"café\""},
		{"html escaped", json.RawMessage(`"<&>"`), "\"\\u003c\\u0026\\u003e\""},
		{"js escaped", json.RawMessage("\"\xe2\x80\xa8\""), "\"\\u2028\""},
		{"invalid utf8 kept", json.RawMessage("\"\xff\""), "\"\xff\""},
		{"whitespace compacted", json.RawMessage(" { \"a\" : [ 1 , 2 ] } "), `{"a":[1,2]}`},
		{"duplicate keys kept", json.RawMessage(`{"a":1,"a":2}`), `{"a":1,"a":2}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := Item{Value: slices.Clone(tt.value)}
			out := in.DeepCopy()
			assert.Equal(t, tt.want, string(out.Value))
			assert.Equal(t, tt.value, in.Value, "input unchanged")
			if len(in.Value) > 0 {
				out.Value[0] = 'X'
				assert.NotEqual(t, byte('X'), in.Value[0], "copy must not share memory")
			}
		})
	}
	for _, invalid := range []string{"", "+5", "TRUE", `{"a":`} {
		t.Run("invalid "+strconv.Quote(invalid), func(t *testing.T) {
			in := Item{Value: json.RawMessage(invalid)}
			assert.Panics(t, func() { in.DeepCopy() })
		})
	}
}

// TestItem_MatchesLegacy checks every corpus value against legacyItem.
func TestItem_MatchesLegacy(t *testing.T) {
	for _, v := range itemCorpus {
		t.Run(strconv.Quote(v), func(t *testing.T) {
			assertItemMatchesLegacy(t, []byte(v))
		})
	}
	t.Run("nil", func(t *testing.T) {
		assertItemMatchesLegacy(t, nil)
	})
}

// FuzzItem_MatchesLegacy checks that Item behaves exactly like legacyItem
// for any raw value. Run with: go test -fuzz FuzzItem_MatchesLegacy
func FuzzItem_MatchesLegacy(f *testing.F) {
	for _, v := range itemCorpus {
		f.Add([]byte(v))
	}
	f.Fuzz(assertItemMatchesLegacy)
}

// capture runs fn and reports whether it panicked. Panic messages are not
// compared: only their wording differs.
func capture[T any](fn func() T) (result T, panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	return fn(), false
}

type marshalResult struct {
	JSON string
	Err  bool
}

func marshalString(v any) marshalResult {
	b, err := json.Marshal(v)
	return marshalResult{string(b), err != nil}
}

func assertItemMatchesLegacy(t *testing.T, raw []byte) {
	newItem := func() Item { return Item{Value: slices.Clone(raw)} }
	oldItem := func() legacyItem { return legacyItem{Value: slices.Clone(raw)} }

	t.Run("GetType", func(t *testing.T) {
		item, old := newItem(), oldItem()
		assert.Equal(t, old.GetType(), item.GetType())
	})
	t.Run("DeepCopy", func(t *testing.T) {
		item, old := newItem(), oldItem()
		got, gotPanic := capture(func() json.RawMessage { return item.DeepCopy().Value })
		want, wantPanic := capture(func() json.RawMessage {
			out := legacyItem{}
			old.DeepCopyInto(&out)
			return out.Value
		})
		assert.Equal(t, wantPanic, gotPanic, "panics")
		assert.Equal(t, want == nil, got == nil, "nil")
		assert.Equal(t, string(want), string(got))
		assert.Equal(t, string(raw), string(item.Value), "input unchanged")
	})
	t.Run("String", func(t *testing.T) {
		item, old := newItem(), oldItem()
		got, gotPanic := capture(item.String)
		want, wantPanic := capture(old.String)
		assert.Equal(t, wantPanic, gotPanic, "panics")
		assert.Equal(t, want, got)
	})
	t.Run("Format", func(t *testing.T) {
		item, old := newItem(), oldItem()
		if _, panics := capture(old.String); panics {
			t.Skip("fmt reports the String panic, whose wording is not compared")
		}
		got := fmt.Sprintf("%v|%s", item, []Item{item})
		want := fmt.Sprintf("%v|%s", old, []legacyItem{old})
		assert.Equal(t, want, got)
	})
	t.Run("GetStrVal", func(t *testing.T) {
		item, old := newItem(), oldItem()
		assert.Equal(t, old.GetStrVal(), item.GetStrVal())
	})
	t.Run("GetListVal", func(t *testing.T) {
		item, old := newItem(), oldItem()
		got, want := item.GetListVal(), old.GetListVal()
		assert.Equal(t, want == nil, got == nil, "nil")
		require.Len(t, got, len(want))
		for i := range want {
			assert.Equal(t, string(want[i].Value), string(got[i].Value))
		}
	})
	t.Run("GetMapVal", func(t *testing.T) {
		item, old := newItem(), oldItem()
		got, want := item.GetMapVal(), old.GetMapVal()
		assert.Equal(t, want == nil, got == nil, "nil")
		require.Len(t, got, len(want))
		for k, v := range want {
			assert.Equal(t, string(v.Value), string(got[k].Value), k)
		}
	})
	t.Run("Marshal", func(t *testing.T) {
		item, old := newItem(), oldItem()
		assert.Equal(t, marshalString(old), marshalString(item), "value")
		assert.Equal(t, marshalString(&old), marshalString(&item), "pointer")
		assert.Equal(t, marshalString([]legacyItem{old, old}), marshalString([]Item{item, item}), "list")
		assert.Equal(t, marshalString(map[string]legacyItem{"k": old}), marshalString(map[string]Item{"k": item}), "map")
	})
	t.Run("Unmarshal", func(t *testing.T) {
		item, itemErr := ParseItem(string(raw))
		old, oldErr := legacyParseItem(string(raw))
		assert.Equal(t, oldErr, itemErr, "ParseItem error")
		assert.Equal(t, string(old.Value), string(item.Value), "ParseItem")

		list := "[" + string(raw) + "]"
		var items []Item
		var olds []legacyItem
		itemErr = json.Unmarshal([]byte(list), &items)
		oldErr = json.Unmarshal([]byte(list), &olds)
		assert.Equal(t, oldErr == nil, itemErr == nil, "list error")
		require.Len(t, items, len(olds))
		for i := range olds {
			assert.Equal(t, string(olds[i].Value), string(items[i].Value))
		}

		obj := `{"k":` + string(raw) + "}"
		var itemMap map[string]Item
		var oldMap map[string]legacyItem
		itemErr = json.Unmarshal([]byte(obj), &itemMap)
		oldErr = json.Unmarshal([]byte(obj), &oldMap)
		assert.Equal(t, oldErr == nil, itemErr == nil, "map error")
		assert.Equal(t, string(oldMap["k"].Value), string(itemMap["k"].Value))
	})
}
