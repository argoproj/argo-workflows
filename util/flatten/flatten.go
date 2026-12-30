package flatten

import (
	"bytes"
	"encoding/json"
	"fmt"
)

func toMap(in any) map[string]any {
	data, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil
	}
	return out
}

func flattenWithPrefix(in map[string]any, out map[string]string, prefix string) {
	for k, v := range in {
		if v == nil {
			continue
		}
		if nested, ok := v.(map[string]any); ok {
			flattenWithPrefix(nested, out, prefix+k+".")
			continue
		}
		out[prefix+k] = fmt.Sprintf("%v", v)
	}
}

// Flatten converts a struct into a map[string]string using dot-notation.
// E.g. listOptions.continue="10"
func Flatten(in any) map[string]string {
	out := make(map[string]string)
	flattenWithPrefix(toMap(in), out, "")
	return out
}
