// Original to blis. EXPERIMENTAL: Layer 2's key laws (DESIGN_R4 §2.5.3, W2 findings 6 and 12).

package facts

import (
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
)

func impl() kernelimpls.Implementation {
	return kernelimpls.Implementation{Primitive: "attention.decode", Selection: "attention backend FLASH_ATTN",
		Library: "vllm-flash-attn", LibraryVersion: "2.7.4", Variant: "flash_fwd_splitkv", TargetArch: "sm_90a",
		HashBasis: kernelimpls.HashSource, HashInputs: []string{"csrc/flash_attn/a.cu"}, CodeHash: "abc123",
		Toolkit: "cuda-12.8", SelectedBy: []string{"vllm/v1/attention/backends/flash_attn.py:1"}}
}

// GIVEN a kernel_impls row WHEN any input of its identity (library, version, variant, arch, code
// hash, toolchain) is perturbed THEN its facts key changes; WHEN a field outside the identity is
// perturbed (the primitive, selection site, hash basis and inputs, the engine's call sites) THEN
// it does not. Every string field of the row is classified, so a new one fails until it is.
func TestTheFactsKeyHoldsExactlyTheRowsIdentity(t *testing.T) {
	identity := map[string]bool{"Library": true, "LibraryVersion": true, "Variant": true, "TargetArch": true, "CodeHash": true, "Toolkit": true}
	outside := map[string]bool{"Primitive": true, "Selection": true, "HashBasis": true, "HashInputs": true, "SelectedBy": true}
	rt := reflect.TypeFor[kernelimpls.Implementation]()
	base := KeyOf(RowOf(impl()), Instance{Kernel: 1, Config: 2})
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !identity[f.Name] && !outside[f.Name] {
			t.Errorf("kernelimpls.Implementation.%s is neither identity nor outside it", f.Name)
			continue
		}
		x := impl()
		v := reflect.ValueOf(&x).Elem().Field(i)
		switch v.Kind() {
		case reflect.String:
			v.SetString(v.String() + "x")
		case reflect.Slice:
			v.Set(reflect.Append(v, reflect.ValueOf("x")))
		}
		if moved := KeyOf(RowOf(x), Instance{Kernel: 1, Config: 2}) != base; moved != identity[f.Name] {
			t.Errorf("perturbing %s moves the key: %v, want %v", f.Name, moved, identity[f.Name])
		}
	}
	for _, inst := range []Instance{{Kernel: 2, Config: 2}, {Kernel: 1, Config: 3}} {
		if KeyOf(RowOf(impl()), inst) == base {
			t.Errorf("instance %+v keys as kernel 1 config 2", inst)
		}
	}
}

// GIVEN a row WHEN any identity field is empty, or the arch is not in the sm_* form THEN it is
// refused naming Layer 2 (an unidentified build never shares facts with another).
func TestUnidentifiedRowsAreRefused(t *testing.T) {
	if err := RowOf(impl()).Validate(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*Row){
		"library": func(r *Row) { r.Library = "" }, "version": func(r *Row) { r.Version = "" },
		"variant": func(r *Row) { r.Variant = "" }, "arch": func(r *Row) { r.Arch = "" },
		"code hash": func(r *Row) { r.CodeHash = "" }, "toolchain": func(r *Row) { r.Toolchain = "" },
		"arch 9.0": func(r *Row) { r.Arch = "9.0" }, "arch sm90": func(r *Row) { r.Arch = "sm90" },
	} {
		r := RowOf(impl())
		edit(&r)
		if err := r.Validate(); err == nil || !strings.HasPrefix(err.Error(), "layer 2") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
