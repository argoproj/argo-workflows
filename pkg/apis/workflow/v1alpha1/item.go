package v1alpha1

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	jsonutil "github.com/argoproj/argo-workflows/v4/util/json"
)

// Type represents the stored type of Item.
type Type int

const (
	Number Type = iota
	String
	Bool
	Map
	List
)

// Item expands a single workflow step into multiple parallel steps
// The value of Item can be a map, string, bool, or number
//
// +protobuf.options.(gogoproto.goproto_stringer)=false
type Item struct {
	Value json.RawMessage `json:"-" protobuf:"bytes,1,opt,name=value,casttype=encoding/json.RawMessage"`
}

func ParseItem(s string) (Item, error) {
	item := Item{}
	return item, json.Unmarshal([]byte(s), &item)
}

// GetType classifies the value. It runs for every item of every
// withItems/withParam expansion, so well-formed values are classified from
// their first byte, without decoding them. Anything else takes the original
// trial-parse path, getTypeByTrialParse, whose results GetType keeps
// exactly, including the surprising ones: null is a List, padded scalars and
// numbers out of float64 range are Strings, and Go's ParseBool/ParseFloat
// spellings (TRUE, NaN, +5) are Bools and Numbers.
func (i *Item) GetType() Type {
	v := i.Value
	if len(v) == 0 {
		return String
	}
	switch v[0] {
	case '"':
		// No trial parse accepts a value starting with a quote.
		return String
	case '[':
		return containerType(v, List)
	case '{':
		return containerType(v, Map)
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		// ParseFloat accepts whatever Atoi does, and a value that neither
		// accepts cannot be a Bool, List or Map.
		if _, err := strconv.ParseFloat(string(v), 64); err == nil {
			return Number
		}
		return String
	case 't', 'f', 'n':
		switch string(v) {
		case "true", "false":
			return Bool
		case "null":
			return List // json.Unmarshal into a []any accepts null
		}
	}
	return getTypeByTrialParse(v)
}

// containerType is GetType for a value starting with [ or {: kind if
// json.Unmarshal into a []any or a map[string]any accepts it, which is when
// it is valid JSON whose numbers all fit a float64.
func containerType(v []byte, kind Type) Type {
	if !json.Valid(v) || hasOutOfRangeNumber(v) {
		return String
	}
	return kind
}

// hasOutOfRangeNumber reports whether the valid JSON v holds a number that
// overflows a float64.
func hasOutOfRangeNumber(v []byte) bool {
	for j := 0; j < len(v); j++ {
		switch c := v[j]; {
		case c == '"':
			for j++; v[j] != '"'; j++ {
				if v[j] == '\\' {
					j++
				}
			}
		case c == '-' || '0' <= c && c <= '9':
			end := j + 1
			for end < len(v) && strings.IndexByte("0123456789.eE+-", v[end]) >= 0 {
				end++
			}
			// Without an exponent, 308 characters cannot reach 1e308.
			if num := v[j:end]; len(num) > 308 || bytes.ContainsAny(num, "eE") {
				if _, err := strconv.ParseFloat(string(num), 64); err != nil {
					return true
				}
			}
			j = end - 1
		}
	}
	return false
}

// getTypeByTrialParse is the original GetType, which defines its results.
func getTypeByTrialParse(v []byte) Type {
	strValue := string(v)
	if _, err := strconv.Atoi(strValue); err == nil {
		return Number
	}
	if _, err := strconv.ParseFloat(strValue, 64); err == nil {
		return Number
	}
	if _, err := strconv.ParseBool(strValue); err == nil {
		return Bool
	}
	var list []any
	if err := json.Unmarshal(v, &list); err == nil {
		return List
	}
	var object map[string]any
	if err := json.Unmarshal(v, &object); err == nil {
		return Map
	}
	return String
}

func (i *Item) UnmarshalJSON(value []byte) error {
	return i.Value.UnmarshalJSON(value)
}

func (i *Item) String() string {
	// The value as json.Marshal writes it, normalised (e.g. white-space).
	// A small value is formatted on the stack.
	var buf [64]byte
	x, err := i.appendMarshalled(buf[:0])
	if err != nil {
		panic(err)
	}
	// this convenience to remove quotes from strings will cause many problems
	if x[0] == '"' {
		return jsonutil.Fix(string(x[1 : len(x)-1]))
	}
	return jsonutil.Fix(string(x))
}

func (i Item) Format(s fmt.State, _ rune) {
	_, _ = fmt.Fprintf(s, "%s", i.String())
}

func (i Item) MarshalJSON() ([]byte, error) {
	return i.Value.MarshalJSON()
}

// appendMarshalled appends the value to dst exactly as json.Marshal writes
// it: compacted, with <, >, &, U+2028 and U+2029 escaped, and nil as null.
func (i *Item) appendMarshalled(dst []byte) ([]byte, error) {
	if i.Value == nil {
		return append(dst, "null"...), nil
	}
	return jsontext.AppendFormat(dst, i.Value, json.DefaultOptionsV1())
}

// DeepCopyInto copies the value as json.Marshal writes it (see
// appendMarshalled), as the JSON round trip this replaces did, so a copy
// still compares equal to one made by an older controller. It panics if the
// value is not valid JSON.
func (i *Item) DeepCopyInto(out *Item) {
	value, err := i.appendMarshalled(make([]byte, 0, len(i.Value)))
	if err != nil {
		panic(err)
	}
	out.Value = value
}

// OpenAPISchemaType returns the OpenAPI schema type for Item.
// See: https://github.com/kubernetes/kube-openapi/tree/master/pkg/generators
func (i Item) OpenAPISchemaType() []string {
	return nil
}

func (i Item) OpenAPISchemaFormat() string { return "" }

// GetMapVal returns the Item value as a map. You MUST assert `GetType() == Map` before invocation as this does not return errors.
func (i *Item) GetMapVal() map[string]Item {
	val := make(map[string]Item)
	_ = json.Unmarshal(i.Value, &val)
	return val
}

// GetListVal returns the Item value as a list. You MUST assert `GetType() == List` before invocation as this does not return errors.
func (i *Item) GetListVal() []Item {
	val := make([]Item, 0)
	_ = json.Unmarshal(i.Value, &val)
	return val
}

// GetStrVal returns the Item value as a string. You MUST assert `GetType() == String` before invocation as this does not return errors.
func (i *Item) GetStrVal() string {
	if s, ok := plainString(i.Value); ok {
		return s
	}
	val := ""
	_ = json.Unmarshal(i.Value, &val)
	return val
}

// plainString returns the contents of v if it is a JSON string without
// escapes or invalid UTF-8, which is what json.Unmarshal would decode it to.
func plainString(v []byte) (string, bool) {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return "", false
	}
	contents := v[1 : len(v)-1]
	for _, c := range contents {
		if c < ' ' || c == '"' || c == '\\' {
			return "", false
		}
	}
	if !utf8.Valid(contents) {
		return "", false
	}
	return string(contents), true
}
