package config

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/goccy/go-yaml"
)

// unknownKeys lists keys of the file that no config field reads, so that a
// typo does not silently fall back to a default. Top-level "x-" keys are
// allowed: they hold YAML anchors.
func unknownKeys(raw []byte) ([]string, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	for k := range doc {
		if strings.HasPrefix(k, "x-") {
			delete(doc, k)
		}
	}
	var out []string
	walkKeys(reflect.TypeOf(Config{}), doc, "", &out)
	sort.Strings(out)
	return out, nil
}

type customYAML interface {
	UnmarshalYAML(func(interface{}) error) error
}

func walkKeys(t reflect.Type, v any, path string, out *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(reflect.TypeOf((*customYAML)(nil)).Elem()) {
		return
	}
	switch t.Kind() {
	case reflect.Slice:
		list, _ := v.([]any)
		for i, e := range list {
			walkKeys(t.Elem(), e, fmt.Sprintf("%s[%d]", path, i), out)
		}
	case reflect.Struct:
		m, _ := v.(map[string]any)
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			if name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ","); name != "" {
				fields[name] = t.Field(i).Type
			}
		}
		for k, e := range m {
			where := strings.TrimPrefix(path+"."+k, ".")
			if ft, ok := fields[k]; ok {
				walkKeys(ft, e, where, out)
			} else {
				*out = append(*out, where)
			}
		}
	}
}
