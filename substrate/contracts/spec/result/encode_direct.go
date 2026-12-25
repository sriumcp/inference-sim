package result

import (
	"bytes"
	"encoding"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/substrate/contracts/check"
)

// The JSON form of a Result is defined through yaml.v3: a value is encoded to a YAML node, and the
// node written as JSON (nodeJSON). Most of a Result is plain structs, slices, numbers and short
// strings, whose JSON text follows from the value alone; directJSON writes those without building
// the node, and hands everything else (maps, interfaces, nodes, types with their own marshalling,
// fields that may be infinite, strings outside printable ASCII) to nodeJSON where it stands. The
// bytes are the same either way (TestDirectJSONIsTheNodeJSON).

// nodeJSON writes v, a value of the type t the document declares, through its YAML node.
func nodeJSON(w *bytes.Buffer, v any, t reflect.Type, indent string) error {
	var n yaml.Node
	if err := n.Encode(v); err != nil {
		return err
	}
	// JSON has no infinity: a field that opts in to +infinity is written as the string
	// "inf", which the reader reads back as .inf for that field and no other. A type that reads
	// itself opts none of its fields in.
	if t.Implements(unmarshalerType) || reflect.PointerTo(t).Implements(unmarshalerType) {
		return writeJSON(w, &n, indent)
	}
	for _, s := range validate.InfinityNodes(&n, t) {
		if s.ShortTag() == "!!float" && strings.EqualFold(strings.TrimLeft(s.Value, "+"), ".inf") {
			*s = *str(JSONInfinity)
		}
	}
	return writeJSON(w, &n, indent)
}

// directJSON writes v as nodeJSON does.
func directJSON(w *bytes.Buffer, v reflect.Value, indent string) error {
	p := planOf(v.Type())
	switch p.kind {
	case planPointer:
		if v.IsNil() {
			w.WriteString("null")
			return nil
		}
		return directJSON(w, v.Elem(), indent)
	case planStruct:
		inner := indent + "  "
		open := false
		for i := range p.fields {
			f := &p.fields[i]
			fv := v.Field(f.index)
			if f.omitEmpty && emptyValue(fv) {
				continue
			}
			if open {
				w.WriteString(",\n")
			} else {
				w.WriteString("{\n")
				open = true
			}
			w.WriteString(inner)
			w.WriteString(f.key)
			if err := directJSON(w, fv, inner); err != nil {
				return err
			}
		}
		if !open {
			w.WriteString("{}")
			return nil
		}
		w.WriteByte('\n')
		w.WriteString(indent)
		w.WriteByte('}')
		return nil
	case planSlice:
		n := v.Len()
		if n == 0 {
			w.WriteString("[]")
			return nil
		}
		inner := indent + "  "
		w.WriteString("[\n")
		for i := 0; i < n; i++ {
			if i > 0 {
				w.WriteString(",\n")
			}
			w.WriteString(inner)
			if err := directJSON(w, v.Index(i), inner); err != nil {
				return err
			}
		}
		w.WriteByte('\n')
		w.WriteString(indent)
		w.WriteByte(']')
		return nil
	case planString:
		if s := v.String(); printableASCII(s) {
			w.WriteByte('"')
			w.WriteString(s)
			w.WriteByte('"')
			return nil
		}
	case planInt:
		w.Write(strconv.AppendInt(w.AvailableBuffer(), v.Int(), 10))
		return nil
	case planUint:
		w.Write(strconv.AppendUint(w.AvailableBuffer(), v.Uint(), 10))
		return nil
	case planBool:
		w.Write(strconv.AppendBool(w.AvailableBuffer(), v.Bool()))
		return nil
	case planFloat:
		// Negative zero prints as "-0", an integer to YAML, and reads as 0.
		if f := v.Float(); !math.IsNaN(f) && !math.IsInf(f, 0) {
			if f == 0 {
				f = 0
			}
			w.Write(strconv.AppendFloat(w.AvailableBuffer(), f, 'g', -1, v.Type().Bits()))
			return nil
		}
	}
	return nodeJSON(w, v.Interface(), v.Type(), indent)
}

// printableASCII is whether s is written between quotes as it is.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// emptyValue is yaml.v3's isZero, which decides what omitempty leaves out.
func emptyValue(v reflect.Value) bool {
	kind := v.Kind()
	if v.Type().Implements(isZeroerType) {
		if (kind == reflect.Pointer || kind == reflect.Interface) && v.IsNil() {
			return true
		}
		return v.Interface().(yaml.IsZeroer).IsZero()
	}
	switch kind {
	case reflect.String, reflect.Slice, reflect.Map:
		return v.Len() == 0
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Struct:
		for i := v.NumField() - 1; i >= 0; i-- {
			if v.Type().Field(i).PkgPath == "" && !emptyValue(v.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array, reflect.Chan, reflect.Func, reflect.Complex64, reflect.Complex128:
		return false
	}
	return v.IsZero()
}

type planKind uint8

const (
	planNode planKind = iota // through the YAML node
	planPointer
	planStruct
	planSlice
	planString
	planInt
	planUint
	planBool
	planFloat
)

// typePlan is how directJSON writes a type.
type typePlan struct {
	kind   planKind
	fields []planField
}

type planField struct {
	index     int
	key       string // the quoted key, a colon and a space
	omitEmpty bool
}

var (
	plans sync.Map // reflect.Type -> *typePlan

	isZeroerType      = reflect.TypeFor[yaml.IsZeroer]()
	marshalerType     = reflect.TypeFor[yaml.Marshaler]()
	unmarshalerType   = reflect.TypeFor[yaml.Unmarshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
)

func planOf(t reflect.Type) *typePlan {
	if p, ok := plans.Load(t); ok {
		return p.(*typePlan)
	}
	p, _ := plans.LoadOrStore(t, makePlan(t))
	return p.(*typePlan)
}

func makePlan(t reflect.Type) *typePlan {
	node := &typePlan{kind: planNode}
	for _, x := range []reflect.Type{t, reflect.PointerTo(t)} {
		if x.Implements(marshalerType) || x.Implements(unmarshalerType) || x.Implements(textMarshalerType) {
			return node
		}
	}
	switch t {
	case reflect.TypeFor[yaml.Node](), reflect.TypeFor[time.Time](), reflect.TypeFor[time.Duration]():
		return node
	}
	switch t.Kind() {
	case reflect.Pointer:
		if planOf(t.Elem()).kind == planNode {
			return node
		}
		return &typePlan{kind: planPointer}
	case reflect.Struct:
		return structPlan(t)
	case reflect.Slice, reflect.Array:
		return &typePlan{kind: planSlice}
	case reflect.String:
		return &typePlan{kind: planString}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &typePlan{kind: planInt}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &typePlan{kind: planUint}
	case reflect.Bool:
		return &typePlan{kind: planBool}
	case reflect.Float32, reflect.Float64:
		return &typePlan{kind: planFloat}
	}
	return node
}

// structPlan plans a struct whose every field has a plain yaml tag; one with an inline field, an
// embedded one, an untagged one or one that may hold infinity goes through the node.
func structPlan(t reflect.Type) *typePlan {
	p := &typePlan{kind: planStruct}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous || validate.AllowsInfinity(f) {
			return &typePlan{kind: planNode}
		}
		if f.PkgPath != "" {
			continue
		}
		name, flags, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "-" && flags == "" {
			continue
		}
		if name == "" || !printableASCII(name) {
			return &typePlan{kind: planNode}
		}
		pf := planField{index: i, key: fmt.Sprintf("%q: ", name)}
		for _, flag := range strings.Split(flags, ",") {
			switch flag {
			case "omitempty":
				pf.omitEmpty = true
			case "", "flow":
			default:
				return &typePlan{kind: planNode}
			}
		}
		p.fields = append(p.fields, pf)
	}
	return p
}
