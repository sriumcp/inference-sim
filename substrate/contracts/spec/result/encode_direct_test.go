package result

import (
	"bytes"
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// fill sets v to a random value of its type, reaching the corners an encoder can get wrong: empty
// and nil containers, zeros under omitempty, negative zero, very large and small numbers, and
// strings YAML would read as something else or that JSON must escape.
func fill(rng *rand.Rand, v reflect.Value, depth int) {
	texts := []string{"", "a", "true", "null", "~", "12", "1e3", "0x1f", "1:30", "2020-01-02", "yes", "<<", "- x", "a: b", "# c",
		" lead", "trail ", "quo\"te", `back\slash`, "tab\there", "two\nlines\n", "é", "\u2028", "<b>&", "{", "[1]", "\x7f", "'", "%", "@x", "\xff\xfe"}
	floats := []float64{0, math.Copysign(0, -1), 1, -1, 2.5, 1e5, 1e20, 1e21, 1e22, 1e-5, 1e-7, 123456789.125, math.MaxFloat64, math.SmallestNonzeroFloat64, 1 << 53, 9.3e18, 1.9e19}
	switch v.Kind() {
	case reflect.Pointer:
		if depth > 6 || rng.Intn(4) == 0 {
			return
		}
		v.Set(reflect.New(v.Type().Elem()))
		fill(rng, v.Elem(), depth+1)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Unix(rng.Int63n(1e9), 0).UTC()))
			return
		}
		if v.Type() == reflect.TypeFor[yaml.Node]() {
			var n yaml.Node
			_ = n.Encode(map[string]any{"k": floats[rng.Intn(len(floats))], "l": []string{texts[1+rng.Intn(3)]}})
			v.Set(reflect.ValueOf(n))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath == "" && rng.Intn(5) > 0 {
				fill(rng, v.Field(i), depth+1)
			}
		}
	case reflect.Slice:
		if depth > 8 {
			return
		}
		s := reflect.MakeSlice(v.Type(), rng.Intn(3), 4)
		for i := 0; i < s.Len(); i++ {
			fill(rng, s.Index(i), depth+1)
		}
		v.Set(s)
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			fill(rng, v.Index(i), depth+1)
		}
	case reflect.Map:
		if depth > 8 {
			return
		}
		m := reflect.MakeMap(v.Type())
		for i := rng.Intn(3); i > 0; i-- {
			k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			fill(rng, k, depth+1)
			fill(rng, e, depth+1)
			if k.Kind() != reflect.String || k.Len() > 0 && k.String() != "<<" {
				m.SetMapIndex(k, e)
			}
		}
		v.Set(m)
	case reflect.Interface:
		if v.NumMethod() == 0 {
			v.Set(reflect.ValueOf([]any{texts[rng.Intn(len(texts))], floats[rng.Intn(len(floats))], 7, true, map[string]any{"a": 2.0, "b": nil}}[rng.Intn(5)]))
		}
	case reflect.String:
		v.SetString(texts[rng.Intn(len(texts))])
	case reflect.Float32, reflect.Float64:
		v.SetFloat(floats[rng.Intn(len(floats))])
	case reflect.Bool:
		v.SetBool(rng.Intn(2) == 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt([]int64{0, 1, -1, 100, math.MaxInt64, math.MinInt64}[rng.Intn(6)])
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint([]uint64{0, 1, math.MaxUint64}[rng.Intn(3)])
	}
}

// Differential: over random Results, and a type with every kind of field, the JSON written
// directly is byte for byte the JSON of the value's YAML node, which defines it; and where the
// node has no JSON form neither is written.
func TestDirectJSONIsTheNodeJSON(t *testing.T) {
	type plain struct {
		Z yaml.Node      `yaml:"z"`
		D time.Duration  `yaml:"d,omitempty"`
		T time.Time      `yaml:"t"`
		A [3]float32     `yaml:"a"`
		M map[string]int `yaml:"m,omitempty,flow"`
		I any            `yaml:"i"`
		S []string       `yaml:"s,flow"`
		N *plainNested   `yaml:"n,omitempty"`
		U uint64         `yaml:"u"`
		X string         `yaml:"-"`
		L plainInline    `yaml:",inline"`
		F float64        `yaml:"f" infinity:"allowed"`
		q int
	}
	rng := rand.New(rand.NewSource(3))
	written, refused := 0, 0
	for trial := 0; trial < 1500; trial++ {
		var v any
		switch trial % 3 {
		case 0:
			r := &Result{}
			fill(rng, reflect.ValueOf(r).Elem(), 0)
			v = r
		case 1:
			p := &plain{q: 1}
			fill(rng, reflect.ValueOf(p).Elem(), 0)
			if rng.Intn(4) == 0 {
				p.F = math.Inf(1)
			}
			v = p
		default:
			n := &plainNested{}
			fill(rng, reflect.ValueOf(n).Elem(), 0)
			if rng.Intn(4) == 0 {
				n.F = []float64{1, []float64{math.Inf(1), math.Inf(-1), math.NaN()}[rng.Intn(3)]}
			}
			v = n
		}
		var want, got bytes.Buffer
		wantErr := nodeJSON(&want, v, reflect.TypeOf(v), "")
		gotErr := directJSON(&got, reflect.ValueOf(v), "")
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("trial %d: the node's JSON gives error %v, the direct one %v", trial, wantErr, gotErr)
		}
		if wantErr != nil {
			refused++
			continue
		}
		written++
		if !bytes.Equal(want.Bytes(), got.Bytes()) {
			w, g := bytes.Split(want.Bytes(), []byte("\n")), bytes.Split(got.Bytes(), []byte("\n"))
			for i := range w {
				if i >= len(g) || !bytes.Equal(w[i], g[i]) {
					t.Fatalf("trial %d (%T) line %d:\nnode   %s\ndirect %s", trial, v, i, w[i], g[min(i, len(g)-1)])
				}
			}
			t.Fatalf("trial %d: %d lines from the node, %d direct", trial, len(w), len(g))
		}
	}
	if written < 1000 || refused == 0 {
		t.Fatalf("%d documents written and %d refused: the draw misses a branch", written, refused)
	}
}

type plainNested struct {
	F  []float64      `yaml:"f,omitempty"`
	G  float64        `yaml:"g,omitempty"`
	S  *string        `yaml:"s"`
	E  plainInline    `yaml:"e,omitempty"`
	P  []*plainInline `yaml:"p"`
	B  bool           `yaml:"b,omitempty"`
	TT *time.Time     `yaml:"tt,omitempty"`
}

type plainInline struct {
	V int8   `yaml:"v,omitempty"`
	W string `yaml:"w,omitempty"`
}
