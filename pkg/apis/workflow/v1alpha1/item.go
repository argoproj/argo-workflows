package v1alpha1

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"strconv"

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

func (i *Item) GetType() Type {
	strValue := string(i.Value)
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
	if err := json.Unmarshal(i.Value, &list); err == nil {
		return List
	}
	var object map[string]any
	if err := json.Unmarshal(i.Value, &object); err == nil {
		return Map
	}
	return String
}

func (i *Item) UnmarshalJSON(value []byte) error {
	return i.Value.UnmarshalJSON(value)
}

func (i *Item) String() string {
	x, err := json.Marshal(i) // this produces a normalised string, e.g. white-space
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
	val := ""
	_ = json.Unmarshal(i.Value, &val)
	return val
}
