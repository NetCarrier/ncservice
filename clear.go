package ncservice

import (
	"database/sql"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// ClearTag names the struct tag that pairs a clear flag with the field it clears. Codegen
// puts it on each Clear<Name> flag of an update struct: `clears:"<Name>"`, where <Name> is
// the Go name of the field: a list, or a nullable (pointer) field.
const ClearTag = "clears"

// UpdateValues reads an update request's fields for SetValues, like
// Values(u, FilterNotNil), and applies its clear flags, so a field is cleared only on
// purpose:
//   - a field that's left out (or null) is skipped, so the current value stays
//   - a value replaces the current one
//   - its clear flag true clears it: a list becomes empty, and a nullable field goes back
//     to its default (the gorm default tag, as the database would give a new row) or, with
//     none, NULL
//   - [] on a list without the flag is refused rather than ignored, and so is the flag
//     sent with a value.
//
// A list whose flag is true is set to an empty, non-nil list in u itself, so code that
// checks the request's list (e.g. to rewrite a join table) sees it was emptied. Likewise
// a field reset to its default gets the default in u. A field cleared to NULL is returned
// as a Value with Clear set, which SetValues turns into nil. u must be a pointer to a
// struct.
//
// Fields with no clear flag are read as Values(u, FilterNotNil) reads them.
func UpdateValues(u any) ([]Value, error) {
	ref := reflect.ValueOf(u)
	if ref.Kind() != reflect.Ptr || ref.IsNil() || ref.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("UpdateValues: want a pointer to a struct, got %T", u)
	}
	ref = ref.Elem()
	t := ref.Type()
	cleared := make(map[string]bool)
	nulled := make(map[string]bool) // columns set to NULL
	for i := range t.NumField() {
		flagFld := t.Field(i)
		targetName := flagFld.Tag.Get(ClearTag)
		if targetName == "" {
			continue
		}
		targetFld, found := t.FieldByName(targetName)
		if !found || (targetFld.Type.Kind() != reflect.Slice && targetFld.Type.Kind() != reflect.Ptr) {
			return nil, fmt.Errorf("UpdateValues: %s.%s clears %q, which isn't a list or nullable field", t.Name(), flagFld.Name, targetName)
		}
		clearing, err := clearFlagSet(ref.Field(i))
		if err != nil {
			return nil, fmt.Errorf("UpdateValues: %s.%s: %w", t.Name(), flagFld.Name, err)
		}
		target := ref.FieldByIndex(targetFld.Index)
		targetJson, flagJson := apiName(targetFld), apiName(flagFld)
		isList := targetFld.Type.Kind() == reflect.Slice
		sent := !target.IsNil() && (!isList || target.Len() > 0)
		switch {
		case clearing && sent:
			return nil, fmt.Errorf("%w: send %s or %s, not both", ErrUser, targetJson, flagJson)
		case clearing && isList:
			target.Set(reflect.MakeSlice(targetFld.Type, 0, 0))
			cleared[targetFld.Name] = true
		case clearing:
			def, hasDefault, err := gormDefault(targetFld)
			if err != nil {
				return nil, fmt.Errorf("UpdateValues: %s.%s: %w", t.Name(), targetFld.Name, err)
			}
			if hasDefault {
				// back to its default, as a value sent with the request
				target.Set(def)
				break
			}
			cleared[targetFld.Name] = true
			if col, exists := DatabaseColumns(targetFld); exists {
				nulled[col] = true
			}
		case isList && !target.IsNil() && target.Len() == 0:
			return nil, fmt.Errorf("%w: %s can't be emptied with []; to remove every entry, send %s true", ErrUser, targetJson, flagJson)
		}
	}
	vals, err := ReadValues(u, ReadValueOptions{
		ColumnMapper: DatabaseColumns,
		Filter: func(v Value, fld reflect.StructField) bool {
			return cleared[fld.Name] || FilterNotNil(v, fld)
		},
	})
	if err != nil {
		return nil, err
	}
	for i := range vals {
		if nulled[vals[i].Col] && vals[i].Val == nil {
			vals[i].Clear = true
		}
	}
	return vals, nil
}

// checkNoClearFlags refuses a request with a clear flag set, for a read that would
// ignore it: only UpdateValues applies clear flags.
func checkNoClearFlags(h any) error {
	ref := reflect.ValueOf(h)
	if ref.Kind() == reflect.Ptr {
		if ref.IsNil() {
			return nil
		}
		ref = ref.Elem()
	}
	if ref.Kind() != reflect.Struct {
		return nil
	}
	t := ref.Type()
	for i := range t.NumField() {
		if t.Field(i).Tag.Get(ClearTag) == "" {
			continue
		}
		if set, err := clearFlagSet(ref.Field(i)); err != nil || set {
			return fmt.Errorf("Values: %s.%s is set, but clear flags are applied only by UpdateValues", t.Name(), t.Field(i).Name)
		}
	}
	return nil
}

// gormDefault is the field's gorm default tag as a value of the field's pointer type, read
// as the database would read it: through the type's sql.Scanner when it has one (e.g. an
// enum whose database value differs from its API value), otherwise by its kind.
func gormDefault(fld reflect.StructField) (reflect.Value, bool, error) {
	tag := fld.Tag.Get("gorm")
	var def string
	found := false
	for _, part := range strings.Split(tag, ";") {
		if after, ok := strings.CutPrefix(part, "default:"); ok {
			def, found = after, true
		}
	}
	if !found || fld.Type.Kind() != reflect.Ptr {
		return reflect.Value{}, false, nil
	}
	if len(def) >= 2 && def[0] == '\'' && def[len(def)-1] == '\'' {
		def = def[1 : len(def)-1]
	}
	ptr := reflect.New(fld.Type.Elem())
	if scanner, ok := ptr.Interface().(sql.Scanner); ok {
		if err := scanner.Scan([]byte(def)); err != nil {
			return reflect.Value{}, false, fmt.Errorf("default %q: %w", def, err)
		}
		return ptr, true, nil
	}
	elem := ptr.Elem()
	var err error
	switch elem.Kind() {
	case reflect.String:
		elem.SetString(def)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		var n int64
		if n, err = strconv.ParseInt(def, 10, 64); err == nil {
			elem.SetInt(n)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		var n uint64
		if n, err = strconv.ParseUint(def, 10, 64); err == nil {
			elem.SetUint(n)
		}
	case reflect.Float32, reflect.Float64:
		var n float64
		if n, err = strconv.ParseFloat(def, 64); err == nil {
			elem.SetFloat(n)
		}
	case reflect.Bool:
		var b bool
		if b, err = strconv.ParseBool(def); err == nil {
			elem.SetBool(b)
		}
	default:
		err = fmt.Errorf("can't read a default into %s", elem.Type())
	}
	if err != nil {
		return reflect.Value{}, false, fmt.Errorf("default %q: %w", def, err)
	}
	return ptr, true, nil
}

// clearFlagSet reads a clear flag, a bool or *bool, where nil means false.
func clearFlagSet(flag reflect.Value) (bool, error) {
	if flag.Kind() == reflect.Ptr {
		if flag.IsNil() {
			return false, nil
		}
		flag = flag.Elem()
	}
	if flag.Kind() != reflect.Bool {
		return false, fmt.Errorf("a clear flag must be a bool or *bool, not %s", flag.Type())
	}
	return flag.Bool(), nil
}

// apiName is the field's JSON name, as callers know it, falling back to its Go name.
func apiName(fld reflect.StructField) string {
	if name, exists := ApiColumns(fld); exists {
		return name
	}
	return fld.Name
}
