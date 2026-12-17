package config

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

var durationType = reflect.TypeFor[Duration]()

func Keys(v any) []string {
	var out []string
	walkKeys(reflect.TypeOf(v), "", false, &out)
	return out
}

func walkKeys(t reflect.Type, prefix string, inPtr bool, out *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous {
			walkKeys(f.Type, prefix, inPtr, out)
			continue
		}
		ft, ptr := f.Type, f.Type.Kind() == reflect.Pointer
		if ptr {
			ft = ft.Elem()
		}
		switch {
		case isLeaf(ft) && (ptr || inPtr):
			*out = append(*out, prefix+jsonName(f))
		case ft.Kind() == reflect.Struct && ptr:
			walkKeys(ft, prefix+jsonName(f)+".", true, out)
		}
	}
}

func isLeaf(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int64, reflect.Float64:
		return true
	case reflect.Slice:
		return t.Elem().Kind() == reflect.String
	}
	return false
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" {
		return f.Name
	}
	return name
}

func SetKey(v any, key, value string) error {
	keys := Keys(v)
	if !slices.Contains(keys, key) {
		return fmt.Errorf("unknown key %q (one of %s)", key, strings.Join(keys, ", "))
	}
	f, _ := field(reflect.ValueOf(v).Elem(), key, true)
	t := f.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	x, err := parseValue(t, strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("%s: invalid value %q", key, value)
	}
	if f.Kind() == reflect.Pointer {
		p := reflect.New(t)
		p.Elem().Set(x)
		x = p
	}
	f.Set(x)
	return nil
}

func UnsetKey(v any, key string) error {
	keys := Keys(v)
	if !slices.ContainsFunc(keys, func(k string) bool { return k == key || strings.HasPrefix(k, key+".") }) {
		return fmt.Errorf("unknown key %q (one of %s)", key, strings.Join(keys, ", "))
	}
	if f, ok := field(reflect.ValueOf(v).Elem(), key, false); ok {
		f.Set(reflect.Zero(f.Type()))
	}
	return nil
}

func field(s reflect.Value, key string, alloc bool) (reflect.Value, bool) {
	parts := strings.Split(key, ".")
	for i, part := range parts {
		f, ok := fieldByJSON(s, part)
		if !ok {
			return f, false
		}
		if i == len(parts)-1 {
			return f, true
		}
		if f.Kind() == reflect.Pointer {
			if f.IsNil() {
				if !alloc {
					return f, false
				}
				f.Set(reflect.New(f.Type().Elem()))
			}
			f = f.Elem()
		}
		s = f
	}
	return reflect.Value{}, false
}

func fieldByJSON(s reflect.Value, name string) (reflect.Value, bool) {
	t := s.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous {
			if v, ok := fieldByJSON(s.Field(i), name); ok {
				return v, true
			}
			continue
		}
		if f.IsExported() && jsonName(f) == name {
			return s.Field(i), true
		}
	}
	return reflect.Value{}, false
}

func parseValue(t reflect.Type, s string) (reflect.Value, error) {
	v := reflect.New(t).Elem()
	switch {
	case t == durationType:
		d, err := time.ParseDuration(s)
		v.SetInt(int64(d))
		return v, err
	case t.Kind() == reflect.String:
		v.SetString(s)
	case t.Kind() == reflect.Bool:
		b, err := strconv.ParseBool(s)
		v.SetBool(b)
		return v, err
	case t.Kind() == reflect.Int:
		n, err := strconv.Atoi(s)
		v.SetInt(int64(n))
		return v, err
	case t.Kind() == reflect.Float64:
		f, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
		v.SetFloat(f)
		return v, err
	case t.Kind() == reflect.Slice:
		l := []string{}
		for x := range strings.SplitSeq(s, ",") {
			if x = strings.TrimSpace(x); x != "" {
				l = append(l, x)
			}
		}
		v.Set(reflect.ValueOf(l))
	default:
		return v, fmt.Errorf("unsupported type %s", t)
	}
	return v, nil
}

func overlay(dst, src any) []string {
	var keys []string
	overlayValue(reflect.ValueOf(dst).Elem(), reflect.ValueOf(src), "", &keys)
	return keys
}

func overlayValue(dst, src reflect.Value, prefix string, keys *[]string) {
	for i := range src.NumField() {
		f, sv := src.Type().Field(i), src.Field(i)
		if f.Anonymous {
			overlayValue(dst, sv, prefix, keys)
			continue
		}
		if f.Type.Kind() != reflect.Pointer || sv.IsNil() {
			continue
		}
		elem, key := sv.Elem(), prefix+jsonName(f)
		d, ok := fieldByJSON(dst, jsonName(f))
		switch {
		case !ok:
			panic(fmt.Sprintf("config: override %s has no matching field", key))
		case d.Type() == f.Type:
			p := reflect.New(elem.Type())
			p.Elem().Set(cloneValue(elem))
			d.Set(p)
		case d.Type() == elem.Type():
			d.Set(cloneValue(elem))
		case d.Kind() == reflect.Struct:
			overlayValue(d, elem, key+".", keys)
			continue
		case d.Kind() == reflect.Pointer && d.Type().Elem().Kind() == reflect.Struct:
			p := reflect.New(d.Type().Elem())
			if !d.IsNil() {
				p.Elem().Set(d.Elem())
			}
			overlayValue(p.Elem(), elem, key+".", keys)
			d.Set(p)
			continue
		default:
			panic(fmt.Sprintf("config: override %s (%s) does not fit %s", key, f.Type, d.Type()))
		}
		*keys = append(*keys, key)
	}
}

func cloneValue(v reflect.Value) reflect.Value {
	if v.Kind() != reflect.Slice || v.IsNil() {
		return v
	}
	c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
	reflect.Copy(c, v)
	return c
}
