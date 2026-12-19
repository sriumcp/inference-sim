package kernelfacts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// A group's kernels are written front-coded, sorted by name: each kernel is one JSON array
//
//	[shared, "suffix", "arch", member, cubin, regs, maxreg, frame, smem, [maxntid], [reqntid], [cluster], mbar]
//
// where shared is the number of leading bytes its name shares with the previous kernel's name
// and suffix the rest, and member the index of its wheel member in the group's hash inputs. Kernel names are long and sorted names share long prefixes, so this keeps
// the committed files about a third of the size of plain names, and stays a text format.

type groupWire struct {
	Variant    string            `json:"variant"`
	Arch       string            `json:"arch"`
	Toolchain  string            `json:"toolchain"`
	CodeHash   string            `json:"code_hash"`
	HashInputs []string          `json:"hash_inputs"`
	Kernels    []json.RawMessage `json:"kernels"`
}

func shared(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// encodeKernel writes one kernel front-coded against prev.
func encodeKernel(k Kernel, prev string, members []string) ([]byte, error) {
	p := shared(prev, k.Name)
	mi := slices.Index(members, k.Member)
	if mi < 0 {
		return nil, fmt.Errorf("kernel %s: member %s is not among the group's", k.Name, k.Member)
	}
	return json.Marshal([]any{p, k.Name[p:], k.Arch, mi, k.Cubin, k.Regs, k.MaxReg, k.Frame, k.StaticSmem, k.MaxThreads, k.ReqThreads, k.Cluster, k.MBarriers})
}

// MarshalJSON writes the group with its kernels front-coded.
func (g Group) MarshalJSON() ([]byte, error) {
	w := groupWire{Variant: g.Variant, Arch: g.Arch, Toolchain: g.Toolchain, CodeHash: g.CodeHash, HashInputs: g.HashInputs}
	prev := ""
	for _, k := range g.Kernels {
		b, err := encodeKernel(k, prev, g.members())
		if err != nil {
			return nil, err
		}
		w.Kernels = append(w.Kernels, b)
		prev = k.Name
	}
	return json.Marshal(w)
}

// UnmarshalJSON reads a front-coded group, refusing unknown keys and malformed kernels.
func (g *Group) UnmarshalJSON(b []byte) error {
	var w groupWire
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&w); err != nil {
		return err
	}
	*g = Group{Variant: w.Variant, Arch: w.Arch, Toolchain: w.Toolchain, CodeHash: w.CodeHash, HashInputs: w.HashInputs}
	members := g.members()
	var last Kernel
	for i, raw := range w.Kernels {
		prev := last.Name
		var (
			p, mi, ci                 int
			suffix, arch              string
			regs, maxreg, frame, mbar uint32
			smem                      uint64
			thr, req, clu             [3]uint32
		)
		fields := []any{&p, &suffix, &arch, &mi, &ci, &regs, &maxreg, &frame, &smem, &thr, &req, &clu, &mbar}
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return fmt.Errorf("group %s kernel %d: %w", w.Variant, i, err)
		}
		if len(arr) != len(fields) {
			return fmt.Errorf("group %s kernel %d: %d fields, want %d", w.Variant, i, len(arr), len(fields))
		}
		for j, f := range fields {
			if err := json.Unmarshal(arr[j], f); err != nil {
				return fmt.Errorf("group %s kernel %d field %d: %w", w.Variant, i, j, err)
			}
		}
		if p < 0 || p > len(prev) {
			return fmt.Errorf("group %s kernel %d: shared prefix %d longer than the previous name", w.Variant, i, p)
		}
		if mi < 0 || mi >= len(members) {
			return fmt.Errorf("group %s kernel %d: member index %d out of range", w.Variant, i, mi)
		}
		k := Kernel{Name: prev[:p] + suffix, Regs: regs, MaxReg: maxreg, Frame: frame, StaticSmem: smem,
			MaxThreads: thr, ReqThreads: req, Cluster: clu, MBarriers: mbar, Arch: arch, Member: members[mi], Cubin: ci}
		if i > 0 && !last.Less(k) {
			return fmt.Errorf("group %s kernel %d: %s is not after %s: kernels are sorted by name, arch and member, and unique", w.Variant, i, k.Name, last.Name)
		}
		g.Kernels = append(g.Kernels, k)
		last = k
	}
	return nil
}
