package validate

import (
	"reflect"
	"testing"
)

type cacheInner struct {
	A int     `yaml:"a"`
	B float64 `yaml:"b" nonnull:"sequence"`
}

type cacheOuter struct {
	cacheInner `yaml:",inline"`
	C          *cacheInner `yaml:"c"`
	D          string
	E          int `yaml:"-"`
}

// TestYAMLFields_CacheMatchesBuild: the memoized field table equals a fresh build, on the first
// call and on later ones, for plain, inline and pointer fields.
func TestYAMLFields_CacheMatchesBuild(t *testing.T) {
	for _, ty := range []reflect.Type{reflect.TypeOf(cacheOuter{}), reflect.TypeOf(cacheInner{})} {
		want := buildYAMLFields(ty)
		for range 2 {
			if got := yamlFields(ty); !reflect.DeepEqual(got, want) {
				t.Fatalf("%v: cached %v, built %v", ty, got, want)
			}
		}
	}
	if got := yamlFields(reflect.TypeOf(cacheOuter{})); len(got) != 4 {
		t.Fatalf("outer fields %v, want a, b, c, d", got)
	}
}
