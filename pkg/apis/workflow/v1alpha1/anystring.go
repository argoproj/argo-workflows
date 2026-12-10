package v1alpha1

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"
)

// AnyString is a string type whose JSON type is just string.
// It will unmarshall int64, int32, float64, float32, boolean, a plain string and represents it as string.
// It will marshall back to string - marshalling is not symmetric.
type AnyString string

func ParseAnyString(val any) AnyString {
	return AnyString(fmt.Sprintf("%v", val))
}

func AnyStringPtr(val any) *AnyString {
	i := ParseAnyString(val)
	return &i
}

// UnmarshalJSON is called by decoders that do not use UnmarshalJSONFrom, such as
// sigs.k8s.io/json (client-go typed clients) and the unstructured converter.
// It stores a JSON string, number or boolean as a string, formatting numbers
// from their float64 value, and leaves the value unchanged for null, objects
// and arrays. Valid strings, numbers, booleans and null are handled directly;
// anything else goes through unmarshalJSONSlow, the original implementation.
func (i *AnyString) UnmarshalJSON(value []byte) error {
	v := bytes.Trim(value, " \t\r\n")
	switch jsontext.Value(v).Kind() {
	case '"':
		// AppendUnquote fails on invalid UTF-8, which encoding/json instead
		// replaces with U+FFFD, so leave that case to the slow path.
		var buf [64]byte
		if s, err := jsontext.AppendUnquote(buf[:0], v); err == nil {
			*i = AnyString(s)
			return nil
		}
	case 't':
		if string(v) == "true" {
			*i = "true"
			return nil
		}
	case 'f':
		if string(v) == "false" {
			*i = "false"
			return nil
		}
	case 'n':
		if string(v) == "null" {
			return nil
		}
	case '0':
		// IsValid enforces the JSON number grammar, which is stricter than
		// ParseFloat's (no hex, no leading zeros, no "1.").
		if jsontext.Value(v).IsValid() {
			if f, err := strconv.ParseFloat(string(v), 64); err == nil {
				*i = AnyString(strconv.FormatFloat(f, 'f', -1, 64))
				return nil
			}
		}
	}
	return i.unmarshalJSONSlow(value)
}

// unmarshalJSONSlow handles objects, arrays, strings with invalid UTF-8, numbers
// outside the float64 range and invalid JSON, returning encoding/json's errors.
func (i *AnyString) unmarshalJSONSlow(value []byte) error {
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return err
	}
	// encoding/json decodes into any as float64, bool, string, nil, []any or
	// map[string]any, so there are no other numeric types to handle.
	switch v := v.(type) {
	case float64:
		*i = AnyString(strconv.FormatFloat(v, 'f', -1, 64))
	case bool:
		*i = AnyString(strconv.FormatBool(v))
	case string:
		*i = AnyString(v)
	}
	return nil
}

// UnmarshalJSONFrom is called by encoding/json and encoding/json/v2 in
// preference to UnmarshalJSON, and reads strings, booleans and null directly
// from the decoder. For anything else it returns errors.ErrUnsupported without
// reading, so the caller falls back to UnmarshalJSON and reports the same
// errors as before.
func (i *AnyString) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	switch dec.PeekKind() {
	case '"', 't', 'f', 'n':
	default:
		return errors.ErrUnsupported
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch tok.Kind() {
	case '"':
		*i = AnyString(tok.String())
	case 't', 'f':
		*i = AnyString(strconv.FormatBool(tok.Bool()))
	}
	return nil
}

// MarshalJSON produces the same bytes as json.Marshal(string(i)).
func (i AnyString) MarshalJSON() ([]byte, error) {
	if isPlainJSONString(string(i)) {
		// Quote into a stack buffer and copy, so the result is sized exactly
		// even when escaping grows it.
		var buf [128]byte
		b, err := jsontext.AppendQuote(buf[:0], string(i))
		return bytes.Clone(b), err
	}
	return json.Marshal(string(i))
}

// MarshalJSONTo is called by encoding/json and encoding/json/v2 in
// preference to MarshalJSON, and writes the string directly to the encoder.
// Strings the encoder's escaping options could change are written as
// MarshalJSON's output, so the bytes match MarshalJSON under every encoder.
func (i AnyString) MarshalJSONTo(enc *jsontext.Encoder) error {
	if isPlainJSONString(string(i)) {
		return enc.WriteToken(jsontext.String(string(i)))
	}
	b, err := json.Marshal(string(i))
	if err != nil {
		return err
	}
	return enc.WriteValue(b)
}

// isPlainJSONString reports whether s quotes to the same JSON under any
// encoder options: it is valid UTF-8 with no HTML-sensitive characters and
// no U+2028 or U+2029, which are the only differences between options.
func isPlainJSONString(s string) bool {
	for n := 0; n < len(s); {
		c := s[n]
		if c < utf8.RuneSelf {
			if c == '<' || c == '>' || c == '&' {
				return false
			}
			n++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[n:])
		if (r == utf8.RuneError && size == 1) || r == 0x2028 || r == 0x2029 {
			return false
		}
		n += size
	}
	return true
}

func (i AnyString) String() string {
	return string(i)
}
