package v1alpha1

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	kjson "sigs.k8s.io/json"
)

// legacyAnyString is a verbatim copy of the original AnyString JSON
// implementation (decode into any, then type-switch; marshal via
// json.Marshal of the string). It is the reference the current AnyString is
// checked against, so that the observable JSON behaviour does not change.
type legacyAnyString string

func (i *legacyAnyString) UnmarshalJSON(value []byte) error {
	var v any
	err := json.Unmarshal(value, &v)
	if err != nil {
		return err
	}
	switch v := v.(type) {
	case float64:
		*i = legacyAnyString(strconv.FormatFloat(v, 'f', -1, 64))
	case float32:
		*i = legacyAnyString(strconv.FormatFloat(float64(v), 'f', -1, 32))
	case int64:
		*i = legacyAnyString(strconv.FormatInt(v, 10))
	case int32:
		*i = legacyAnyString(strconv.FormatInt(int64(v), 10))
	case bool:
		*i = legacyAnyString(strconv.FormatBool(v))
	case string:
		*i = legacyAnyString(v)
	}
	return nil
}

func (i legacyAnyString) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(i))
}

// anyStringHolder and legacyAnyStringHolder exercise AnyString the way the
// API types use it: as a value, a pointer (Parameter.Value) and a slice
// (Parameter.Enum).
type anyStringHolder struct {
	V AnyString   `json:"v"`
	P *AnyString  `json:"p,omitempty"`
	E []AnyString `json:"e,omitempty"`
}

type legacyAnyStringHolder struct {
	V legacyAnyString   `json:"v"`
	P *legacyAnyString  `json:"p,omitempty"`
	E []legacyAnyString `json:"e,omitempty"`
}

func (h legacyAnyStringHolder) toCurrent() anyStringHolder {
	out := anyStringHolder{V: AnyString(h.V)}
	if h.P != nil {
		p := AnyString(*h.P)
		out.P = &p
	}
	for _, e := range h.E {
		out.E = append(out.E, AnyString(e))
	}
	return out
}

// normaliseErr makes error text comparable between the current and legacy
// types, whose names may appear in error messages.
func normaliseErr(err error) string {
	if err == nil {
		return ""
	}
	return strings.NewReplacer("legacyAnyStringHolder", "anyStringHolder", "legacyAnyString", "AnyString").Replace(err.Error())
}

// anyStringUnmarshalCases pins the behaviour of AnyString.UnmarshalJSON.
// Every case starts from the value "prev" so that "leaves the value
// unchanged" is observable.
var anyStringUnmarshalCases = []struct {
	name    string
	in      string
	want    string
	wantErr bool
}{
	// strings
	{name: "empty string", in: `""`, want: ""},
	{name: "string", in: `"my-string"`, want: "my-string"},
	{name: "string with escapes", in: `"\"q\" \\ \/ \b\f\n\r\t"`, want: "\"q\" \\ / \b\f\n\r\t"},
	{name: "unicode escape", in: `"\u00e9\u003c"`, want: "é<"},
	{name: "surrogate pair", in: `"\ud83d\ude00"`, want: "😀"},
	{name: "lone surrogate", in: `"\ud800"`, want: "\ufffd"},
	{name: "raw unicode", in: `"é😀"`, want: "é😀"},
	{name: "html chars", in: `"<>&"`, want: "<>&"},
	{name: "json in string", in: `"{\"a\":[1,2]}"`, want: `{"a":[1,2]}`},
	{name: "invalid utf8 in string", in: "\"a\xffb\"", want: "a�b"},
	{name: "string with surrounding whitespace", in: " \t\r\n\"x\"\n ", want: "x"},
	{name: "numeric string", in: `"1"`, want: "1"},
	// booleans
	{name: "true", in: `true`, want: "true"},
	{name: "false", in: `false`, want: "false"},
	{name: "true with whitespace", in: ` true `, want: "true"},
	// numbers, formatted via float64
	{name: "zero", in: `0`, want: "0"},
	{name: "negative zero", in: `-0`, want: "-0"},
	{name: "negative zero float", in: `-0.0`, want: "-0"},
	{name: "one", in: `1`, want: "1"},
	{name: "negative", in: `-1`, want: "-1"},
	{name: "one point zero", in: `1.0`, want: "1"},
	{name: "float", in: `0.2`, want: "0.2"},
	{name: "negative float", in: `-1.5`, want: "-1.5"},
	{name: "exponent", in: `1e3`, want: "1000"},
	{name: "upper exponent", in: `1E3`, want: "1000"},
	{name: "plus exponent", in: `1e+3`, want: "1000"},
	{name: "negative exponent", in: `1e-3`, want: "0.001"},
	{name: "small", in: `-1.25e-7`, want: "-0.000000125"},
	{name: "large int", in: `881217801864`, want: "881217801864"},
	{name: "2^53+1 loses precision", in: `9007199254740993`, want: "9007199254740992"},
	{name: "uint64-sized loses precision", in: `12345678901234567890`, want: "12345678901234567000"},
	{name: "1e21 not in exponent form", in: `1e21`, want: "1000000000000000000000"},
	{name: "tiny", in: `1e-20`, want: "0.00000000000000000001"},
	{name: "underflow to zero", in: `1e-400`, want: "0"},
	{name: "number with whitespace", in: " 42\n", want: "42"},
	{name: "overflow", in: `1e400`, wantErr: true},
	{name: "negative overflow", in: `-1e400`, wantErr: true},
	// null, objects and arrays leave the value unchanged
	{name: "null", in: `null`, want: "prev"},
	{name: "null with whitespace", in: ` null `, want: "prev"},
	{name: "empty object", in: `{}`, want: "prev"},
	{name: "object", in: `{"a":1,"b":[true,null]}`, want: "prev"},
	{name: "object duplicate keys", in: `{"a":1,"a":2}`, want: "prev"},
	{name: "object invalid utf8", in: "{\"a\":\"\xff\"}", want: "prev"},
	{name: "empty array", in: `[]`, want: "prev"},
	{name: "array", in: `[1,"a",null,{}]`, want: "prev"},
	// invalid JSON
	{name: "empty input", in: ``, wantErr: true},
	{name: "whitespace only", in: `  `, wantErr: true},
	{name: "truncated true", in: `tru`, wantErr: true},
	{name: "truncated null", in: `nul`, wantErr: true},
	{name: "trailing after null", in: `nullx`, wantErr: true},
	{name: "unterminated string", in: `"abc`, wantErr: true},
	{name: "single quotes", in: `'a'`, wantErr: true},
	{name: "control char in string", in: "\"a\x01\"", wantErr: true},
	{name: "bad escape", in: `"\x"`, wantErr: true},
	{name: "short unicode escape", in: `"\u12"`, wantErr: true},
	{name: "two strings", in: `"a" "b"`, wantErr: true},
	{name: "two numbers", in: `1 2`, wantErr: true},
	{name: "two bools", in: `true false`, wantErr: true},
	{name: "leading zero", in: `01`, wantErr: true},
	{name: "trailing dot", in: `1.`, wantErr: true},
	{name: "leading dot", in: `.5`, wantErr: true},
	{name: "plus sign", in: `+1`, wantErr: true},
	{name: "minus only", in: `-`, wantErr: true},
	{name: "bare exponent", in: `1e`, wantErr: true},
	{name: "hex", in: `0x10`, wantErr: true},
	{name: "NaN", in: `NaN`, wantErr: true},
	{name: "Infinity", in: `Infinity`, wantErr: true},
	{name: "underscore digits", in: `1_000`, wantErr: true},
	{name: "unterminated object", in: `{`, wantErr: true},
	{name: "unterminated array", in: `[`, wantErr: true},
	{name: "missing object value", in: `{"a":}`, wantErr: true},
	{name: "trailing comma", in: `[1,]`, wantErr: true},
}

func TestAnyStringUnmarshalJSONBehaviour(t *testing.T) {
	for _, tc := range anyStringUnmarshalCases {
		t.Run(tc.name, func(t *testing.T) {
			got := AnyString("prev")
			err := got.UnmarshalJSON([]byte(tc.in))

			legacy := legacyAnyString("prev")
			legacyErr := legacy.UnmarshalJSON([]byte(tc.in))

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, string(got))
			}
			assert.Equal(t, normaliseErr(legacyErr), normaliseErr(err), "error matches legacy")
			assert.Equal(t, string(legacy), string(got), "value matches legacy")
		})
	}
}

// anyStringMarshalCases pins the bytes AnyString marshals to, which match
// json.Marshal of a plain string: HTML-sensitive characters and U+2028/U+2029
// are escaped, and invalid UTF-8 is replaced with U+FFFD.
var anyStringMarshalCases = []struct {
	in   string
	want string
}{
	{in: "", want: `""`},
	{in: "my-string", want: `"my-string"`},
	{in: "1", want: `"1"`},
	{in: "0.2", want: `"0.2"`},
	{in: "true", want: `"true"`},
	{in: "with space and {{inputs.parameters.x}}", want: `"with space and {{inputs.parameters.x}}"`},
	{in: `"q" \ /`, want: `"\"q\" \\ /"`},
	{in: "\b\f\n\r\t", want: `"\b\f\n\r\t"`},
	{in: "\x00\x01\x1f\x7f", want: `"\u0000\u0001\u001f` + "\x7f" + `"`},
	{in: "<>&", want: `"\u003c\u003e\u0026"`},
	{in: "a<b", want: `"a\u003cb"`},
	{in: "\u2028\u2029", want: `"\u2028\u2029"`},
	{in: "é😀日本", want: `"é😀日本"`},
	{in: "\ufffd", want: `"` + "\ufffd" + `"`},
	{in: "a\xffb", want: "\"a\ufffdb\""},
	{in: "\xed\xa0\x80", want: "\"\ufffd\ufffd\ufffd\""},
	{in: `{"a":[1,2]}`, want: `"{\"a\":[1,2]}"`},
}

func TestAnyStringMarshalJSONGolden(t *testing.T) {
	for _, tc := range anyStringMarshalCases {
		t.Run(strconv.Quote(tc.in), func(t *testing.T) {
			got, err := AnyString(tc.in).MarshalJSON()
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))

			got, err = json.Marshal(AnyString(tc.in))
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))

			legacy, err := legacyAnyString(tc.in).MarshalJSON()
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(legacy))
		})
	}
}

// anyStringCompatStrings is a varied set of strings for marshal
// comparisons: every single byte, plus runes around the escaping and UTF-8
// boundaries, and combinations of them.
func anyStringCompatStrings() []string {
	var out []string
	for b := range 256 {
		out = append(out, string([]byte{byte(b)}), "x"+string([]byte{byte(b)})+"y")
	}
	for _, r := range []rune{0x7f, 0x80, 0xff, 0x100, 0x7ff, 0x800, 0x2027, 0x2028, 0x2029, 0x202a, 0xd7ff, 0xe000, 0xfffd, 0xfffe, 0xffff, 0x10000, 0x10ffff} {
		out = append(out, string(r), "a"+string(r)+"<")
	}
	for _, tc := range anyStringMarshalCases {
		out = append(out, tc.in)
	}
	return append(out,
		strings.Repeat("a", 1000),
		strings.Repeat("<&>", 100),
		strings.Repeat("é", 100)+"\xc3",
		"\xc3\x28", "\xe2\x82", "\xf0\x9f\x98", "\xf4\x90\x80\x80",
	)
}

func TestAnyStringMarshalMatchesLegacy(t *testing.T) {
	type marshalFunc func(v any) ([]byte, error)
	encoders := map[string]marshalFunc{
		"json.Marshal": json.Marshal,
		"json.Encoder": func(v any) ([]byte, error) {
			var buf bytes.Buffer
			err := json.NewEncoder(&buf).Encode(v)
			return buf.Bytes(), err
		},
		"json.Encoder no HTML escape": func(v any) ([]byte, error) {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			err := enc.Encode(v)
			return buf.Bytes(), err
		},
		"json.MarshalIndent": func(v any) ([]byte, error) { return json.MarshalIndent(v, "", "  ") },
		"jsonv2.Marshal":     func(v any) ([]byte, error) { return jsonv2.Marshal(v) },
		"jsonv2.Marshal v1 options": func(v any) ([]byte, error) {
			return jsonv2.Marshal(v, json.DefaultOptionsV1())
		},
	}
	for _, s := range anyStringCompatStrings() {
		cur, err := AnyString(s).MarshalJSON()
		require.NoError(t, err)
		legacy, err := legacyAnyString(s).MarshalJSON()
		require.NoError(t, err)
		require.Equal(t, string(legacy), string(cur), "MarshalJSON(%q)", s)

		p := AnyString(s)
		lp := legacyAnyString(s)
		current := anyStringHolder{V: AnyString(s), P: &p, E: []AnyString{AnyString(s), "x"}}
		reference := legacyAnyStringHolder{V: legacyAnyString(s), P: &lp, E: []legacyAnyString{legacyAnyString(s), "x"}}
		for name, marshal := range encoders {
			cur, curErr := marshal(current)
			legacy, legacyErr := marshal(reference)
			require.Equal(t, normaliseErr(legacyErr), normaliseErr(curErr), "%s(%q) error", name, s)
			require.Equal(t, string(legacy), string(cur), "%s(%q)", name, s)
		}
	}
}

func TestAnyStringUnmarshalMatchesLegacy(t *testing.T) {
	type unmarshalFunc func(data []byte, v any) error
	decoders := map[string]unmarshalFunc{
		"json.Unmarshal": json.Unmarshal,
		"json.Decoder": func(data []byte, v any) error {
			return json.NewDecoder(bytes.NewReader(data)).Decode(v)
		},
		"sigs.k8s.io/json": kjson.UnmarshalCaseSensitivePreserveInts,
		"jsonv2.Unmarshal": func(data []byte, v any) error { return jsonv2.Unmarshal(data, v) },
		"jsonv2.Unmarshal v1 options": func(data []byte, v any) error {
			return jsonv2.Unmarshal(data, v, json.DefaultOptionsV1())
		},
	}
	for _, tc := range anyStringUnmarshalCases {
		if strings.TrimSpace(tc.in) == "" {
			continue
		}
		docs := []string{
			fmt.Sprintf(`{"v":%s}`, tc.in),
			fmt.Sprintf(`{"v":"prev","p":%s,"e":[%s,"after"]}`, tc.in, tc.in),
			fmt.Sprintf(`{"e":["a",%s],"v":%s,"p":"after"}`, tc.in, tc.in),
		}
		for _, doc := range docs {
			for name, unmarshal := range decoders {
				prev := AnyString("prev")
				legacyPrev := legacyAnyString("prev")
				current := anyStringHolder{V: "prev", P: &prev}
				reference := legacyAnyStringHolder{V: "prev", P: &legacyPrev}
				curErr := unmarshal([]byte(doc), &current)
				legacyErr := unmarshal([]byte(doc), &reference)
				assert.Equal(t, normaliseErr(legacyErr), normaliseErr(curErr), "%s %s: error", name, doc)
				assert.Equal(t, reference.toCurrent(), current, "%s %s: value", name, doc)
			}
		}
	}
}

// TestAnyStringFromUnstructured covers the controller's hot path:
// runtime.DefaultUnstructuredConverter round trips each AnyString through
// json.Marshal and UnmarshalJSON / MarshalJSON.
func TestAnyStringFromUnstructured(t *testing.T) {
	for _, in := range []any{"x", "", "<>&", "é", int64(881217801864), int64(-3), float64(0.2), float64(1e21), true, false, nil, map[string]any{"a": "b"}, []any{"a"}} {
		t.Run(fmt.Sprintf("%T %v", in, in), func(t *testing.T) {
			obj := map[string]any{"v": in, "p": in, "e": []any{in, "after"}}
			prev := AnyString("prev")
			legacyPrev := legacyAnyString("prev")
			current := anyStringHolder{V: "prev", P: &prev}
			reference := legacyAnyStringHolder{V: "prev", P: &legacyPrev}
			curErr := runtime.DefaultUnstructuredConverter.FromUnstructured(obj, &current)
			legacyErr := runtime.DefaultUnstructuredConverter.FromUnstructured(obj, &reference)
			require.Equal(t, normaliseErr(legacyErr), normaliseErr(curErr))
			require.Equal(t, reference.toCurrent(), current)

			un, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&current)
			require.NoError(t, err)
			legacyUn, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&reference)
			require.NoError(t, err)
			require.Equal(t, legacyUn, un)
		})
	}
}

func FuzzAnyStringUnmarshalJSON(f *testing.F) {
	for _, tc := range anyStringUnmarshalCases {
		f.Add([]byte(tc.in))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got := AnyString("prev")
		err := got.UnmarshalJSON(data)
		legacy := legacyAnyString("prev")
		legacyErr := legacy.UnmarshalJSON(data)
		if normaliseErr(err) != normaliseErr(legacyErr) {
			t.Fatalf("UnmarshalJSON(%q) error = %v, legacy %v", data, err, legacyErr)
		}
		if string(got) != string(legacy) {
			t.Fatalf("UnmarshalJSON(%q) = %q, legacy %q", data, got, legacy)
		}

		doc := append(append([]byte(`{"v":`), data...), '}')
		var current anyStringHolder
		var reference legacyAnyStringHolder
		err = json.Unmarshal(doc, &current)
		legacyErr = json.Unmarshal(doc, &reference)
		if normaliseErr(err) != normaliseErr(legacyErr) {
			t.Fatalf("json.Unmarshal(%q) error = %v, legacy %v", doc, err, legacyErr)
		}
		if current.V != reference.toCurrent().V {
			t.Fatalf("json.Unmarshal(%q) = %q, legacy %q", doc, current.V, reference.V)
		}
	})
}

func FuzzAnyStringMarshalJSON(f *testing.F) {
	for _, s := range anyStringCompatStrings() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, err := AnyString(s).MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		legacy, err := legacyAnyString(s).MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, legacy) {
			t.Fatalf("MarshalJSON(%q) = %s, legacy %s", s, got, legacy)
		}
		for _, marshal := range []func(v any) ([]byte, error){
			json.Marshal,
			func(v any) ([]byte, error) { return jsonv2.Marshal(v) },
		} {
			cur, err := marshal(anyStringHolder{V: AnyString(s)})
			if err != nil {
				t.Fatal(err)
			}
			ref, err := marshal(legacyAnyStringHolder{V: legacyAnyString(s)})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(cur, ref) {
				t.Fatalf("marshal(%q) = %s, legacy %s", s, cur, ref)
			}
		}
		if !utf8.ValidString(s) {
			return
		}
		var back AnyString
		if err := json.Unmarshal(got, &back); err != nil || string(back) != s {
			t.Fatalf("round trip of %q = %q, %v", s, back, err)
		}
	})
}
