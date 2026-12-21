// Package fieldtable walks a struct by a table that classifies each of its
// fields, so a new field of the struct can't go unclassified: walking a
// struct with a field the table lacks fails, and Problems, run by a test,
// lists such fields before any struct has one set.
package fieldtable

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Entry classifies one struct field. Nested returns the table of its fields,
// for a struct or pointer-to-struct field whose fields are classified one by
// one, or nil.
type Entry[E any] interface {
	Nested() map[string]E
}

// Walker walks a struct by a table of entries E keyed by Go field name.
type Walker[E Entry[E]] struct {
	// Unclassified is the error for a field of type typ that the table has no
	// entry for.
	Unclassified func(typ reflect.Type, field string) error
	// Visit is called for each field the table classifies with an entry that
	// has no nested table. path is the field's JSON path; src is the field;
	// dst is the same field of the destination, or invalid when there is
	// none.
	Visit func(path string, e E, src, dst reflect.Value) error
}

// Walk visits each field of src, a struct, by table, naming fields by their
// JSON path under path. dst is a zero value of src's type that visits may
// fill, or invalid. A nested pointer field of dst is set only when what its
// visits fill isn't zero.
func (w Walker[E]) Walk(path string, table map[string]E, src, dst reflect.Value) error {
	for i := range src.NumField() {
		sf := src.Type().Field(i)
		e, ok := table[sf.Name]
		if !ok {
			return w.Unclassified(src.Type(), sf.Name)
		}
		s, d := src.Field(i), reflect.Value{}
		if dst.IsValid() {
			d = dst.Field(i)
		}
		fieldPath := JoinPath(path, sf)
		var err error
		if nested := e.Nested(); nested != nil {
			err = w.walkNested(fieldPath, nested, s, d)
		} else {
			err = w.Visit(fieldPath, e, s, d)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// walkNested walks a struct or pointer-to-struct field.
func (w Walker[E]) walkNested(path string, table map[string]E, src, dst reflect.Value) error {
	if src.Kind() != reflect.Pointer {
		return w.Walk(path, table, src, dst)
	}
	if src.IsNil() {
		return nil
	}
	if !dst.IsValid() {
		return w.Walk(path, table, src.Elem(), reflect.Value{})
	}
	filled := reflect.New(src.Type().Elem())
	if err := w.Walk(path, table, src.Elem(), filled.Elem()); err != nil {
		return err
	}
	if !filled.Elem().IsZero() {
		dst.Set(filled)
	}
	return nil
}

// IsUnset reports whether v is effectively unset: nil or empty, or a pointer
// to a zero value (such as `daemon: false`).
func IsUnset(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer:
		return v.IsNil() || IsUnset(v.Elem())
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	default:
		return v.IsZero()
	}
}

// JoinPath appends a field's JSON name to path. Inlined fields add nothing.
func JoinPath(path string, sf reflect.StructField) string {
	name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
	switch {
	case name == "":
		return path
	case path == "":
		return name
	default:
		return path + "." + name
	}
}

// Problems lists what is wrong with table as the classification of struct
// type typ, recursing into nested tables: fields without an entry, entries
// without a field, nested tables on a field that isn't a struct, and what
// check, if not nil, says of each entry without a nested table. It is sorted.
func Problems[E Entry[E]](typ reflect.Type, table map[string]E, check func(typ reflect.Type, sf reflect.StructField, e E) string) []string {
	var problems []string
	for sf := range typ.Fields() {
		e, ok := table[sf.Name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s.%s is not classified", typ, sf.Name))
			continue
		}
		if nested := e.Nested(); nested != nil {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() != reflect.Struct {
				problems = append(problems, fmt.Sprintf("%s.%s has nested fields but is not a struct", typ, sf.Name))
				continue
			}
			problems = append(problems, Problems(ft, nested, check)...)
			continue
		}
		if check != nil {
			if p := check(typ, sf, e); p != "" {
				problems = append(problems, p)
			}
		}
	}
	for name := range table {
		if _, ok := typ.FieldByName(name); !ok {
			problems = append(problems, fmt.Sprintf("%s has no field %s", typ, name))
		}
	}
	slices.Sort(problems)
	return problems
}
