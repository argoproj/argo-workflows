package v1alpha1

import (
	"encoding/json"
	"fmt"
	"strconv"

	jsonutil "github.com/argoproj/argo-workflows/v4/util/json"
)

// legacyItem is a frozen copy of Item as it was before Item used
// encoding/json/v2 directly. It is the oracle for the differential tests in
// item_test.go: Item must behave exactly like it, byte for byte, because Item
// values feed node names, {{item}} substitution and the stored workflow.
// Do not "fix" or modernise this type.
type legacyItem struct {
	Value json.RawMessage
}

func legacyParseItem(s string) (legacyItem, error) {
	item := legacyItem{}
	return item, json.Unmarshal([]byte(s), &item)
}

func (i *legacyItem) GetType() Type {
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

func (i *legacyItem) UnmarshalJSON(value []byte) error {
	return i.Value.UnmarshalJSON(value)
}

func (i *legacyItem) String() string {
	x, err := json.Marshal(i)
	if err != nil {
		panic(err)
	}
	if x[0] == '"' {
		return jsonutil.Fix(string(x[1 : len(x)-1]))
	}
	return jsonutil.Fix(string(x))
}

func (i legacyItem) Format(s fmt.State, _ rune) {
	_, _ = fmt.Fprintf(s, "%s", i.String())
}

func (i legacyItem) MarshalJSON() ([]byte, error) {
	return i.Value.MarshalJSON()
}

func (i *legacyItem) DeepCopyInto(out *legacyItem) {
	inBytes, err := json.Marshal(i)
	if err != nil {
		panic(err)
	}
	err = json.Unmarshal(inBytes, out)
	if err != nil {
		panic(err)
	}
}

func (i *legacyItem) GetMapVal() map[string]legacyItem {
	val := make(map[string]legacyItem)
	_ = json.Unmarshal(i.Value, &val)
	return val
}

func (i *legacyItem) GetListVal() []legacyItem {
	val := make([]legacyItem, 0)
	_ = json.Unmarshal(i.Value, &val)
	return val
}

func (i *legacyItem) GetStrVal() string {
	val := ""
	_ = json.Unmarshal(i.Value, &val)
	return val
}
