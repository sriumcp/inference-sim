package deployment

import (
	"reflect"
	"testing"
)

// TestYAMLFields_CacheMatchesBuild: the memoized field table of every struct reachable from a
// Deployment is the one buildYAMLFields computes, on the first call and on later ones.
func TestYAMLFields_CacheMatchesBuild(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var visit func(reflect.Type)
	visit = func(ty reflect.Type) {
		for ty.Kind() == reflect.Pointer || ty.Kind() == reflect.Slice || ty.Kind() == reflect.Map || ty.Kind() == reflect.Array {
			ty = ty.Elem()
		}
		if ty.Kind() != reflect.Struct || seen[ty] {
			return
		}
		seen[ty] = true
		wantF, wantAny := buildYAMLFields(ty)
		for range 2 {
			gotF, gotAny := yamlFields(ty)
			if !reflect.DeepEqual(gotF, wantF) || gotAny != wantAny {
				t.Fatalf("%v: cached fields %v/%v, built %v/%v", ty, gotF, gotAny, wantF, wantAny)
			}
		}
		for i := 0; i < ty.NumField(); i++ {
			visit(ty.Field(i).Type)
		}
	}
	visit(reflect.TypeOf(Deployment{}))
	if len(seen) < 5 {
		t.Fatalf("visited only %d struct types", len(seen))
	}
}
