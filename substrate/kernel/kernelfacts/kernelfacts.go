// Package kernelfacts reads Layer 2's compiled-kernel facts (DESIGN_R4 §2, the L2 row; §8.0.2):
// per kernel, the registers, shared memory, launch bounds, stack frame and cluster shape the
// toolchain recorded in the pinned wheels' cubins, extracted on the Mac by
// substrate/tools/kernelfacts from substrate/registry/kernelfacts/manifest.yaml.
//
// It is data plus a reader, outside today's code paths (nothing in the standard core imports it)
// and outside substrate/kernel/layered, whose facts.Lookup consumes it through Key.
//
// Keys (DESIGN_R4 §2.5.3, L2 keys are source hash × arch × toolchain): a Group is keyed by
// Library, Version, Variant, Arch (the device class, sm_90a or sm_100a), CodeHash and Toolchain.
// CodeHash is kernelimpls.CodeHash over the wheel's sha256 and the members the kernels came from,
// so it equals the code hash of the kernel_impls row that names the same (library, variant,
// arch) with hash_basis binary.
package kernelfacts

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	check "github.com/inference-sim/inference-sim/substrate/contracts/check"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
)

// Kinds of the two documents.
const (
	ManifestKind = "KernelFactsManifest"
	FileKind     = "KernelFacts"
	// Extractor names the reading rules; a change to them is a new extractor version.
	Extractor = "substrate/kernel/kernelfacts/cubin v1"
)

// Wheel is the binary artifact facts were read from.
type Wheel struct {
	File   string `json:"file" yaml:"file"`
	URL    string `json:"url" yaml:"url"`
	SHA256 string `json:"sha256" yaml:"sha256"`
}

// Manifest lists, per library version, the wheel and the kernel families (variants) whose facts
// are committed. People edit it.
type Manifest struct {
	Kind      string            `json:"kind" yaml:"kind"`
	Libraries []ManifestLibrary `json:"libraries" yaml:"libraries"`
}

// ManifestLibrary is one library version.
type ManifestLibrary struct {
	// Name is the facts file's stem; empty means <library>-<version>. Two wheels of one library
	// version (FlashInfer's per-arch jit-cache wheels, its cubin wheel) need distinct names.
	Name    string `json:"name,omitempty" yaml:"name,omitempty"`
	Library string `json:"library" yaml:"library"`
	Version string `json:"version" yaml:"version"`
	Wheel   Wheel  `json:"wheel" yaml:"wheel"`
	// PinnedBy cites each engine pin that selects this version (DESIGN_R4 §2.5.1).
	PinnedBy []string          `json:"pinned_by" yaml:"pinned_by"`
	Devices  []string          `json:"devices" yaml:"devices"`
	Variants []ManifestVariant `json:"variants" yaml:"variants"`
}

// ManifestVariant claims kernels for one kernel_impls variant: Match is a regular expression
// over the demangled name (the mangled name when it does not demangle), Members optionally one
// over the wheel member path. A kernel claimed by two variants is an error.
type ManifestVariant struct {
	Variant string `json:"variant" yaml:"variant"`
	Match   string `json:"match" yaml:"match"`
	Members string `json:"members,omitempty" yaml:"members,omitempty"`
	Note    string `json:"note,omitempty" yaml:"note,omitempty"`
}

// Kernel is one kernel's facts. Fields the cubin did not record are omitted (zero).
type Kernel struct {
	Name       string    `json:"n"`
	Regs       uint32    `json:"regs"`
	MaxReg     uint32    `json:"maxreg,omitempty"`
	Frame      uint32    `json:"frame,omitempty"`
	StaticSmem uint64    `json:"smem,omitempty"`
	MaxThreads [3]uint32 `json:"maxntid,omitzero"`
	ReqThreads [3]uint32 `json:"reqntid,omitzero"`
	Cluster    [3]uint32 `json:"cluster,omitzero"`
	MBarriers  uint32    `json:"mbar,omitempty"`
	// Arch is the target ptxas compiled for (sm_90, sm_90a, sm_100f, ...), from .note.nv.tkinfo.
	Arch string `json:"arch"`
	// Member is the wheel member that holds the cubin. One mangled name can be compiled into
	// several members (FlashInfer's JIT modules each instantiate their own Params type of one
	// name), with different facts, so (Name, Arch, Member) identifies a kernel.
	Member string `json:"member"`
	// Cubin is the ordinal of the cubin within the member, in fatbin order: a member can hold
	// several cubins for one arch (NCCL builds its kernels twice, at -maxrregcount 96 and 128).
	Cubin int `json:"cubin"`
}

// Less orders kernels by name, arch and member.
func (k Kernel) Less(o Kernel) bool {
	if k.Name != o.Name {
		return k.Name < o.Name
	}
	if k.Arch != o.Arch {
		return k.Arch < o.Arch
	}
	if k.Member != o.Member {
		return k.Member < o.Member
	}
	return k.Cubin < o.Cubin
}

// members lists a group's members from its hash inputs, in order.
func (g Group) members() []string {
	var out []string
	for _, in := range g.HashInputs {
		if m, ok := strings.CutPrefix(in, "member "); ok {
			out = append(out, m)
		}
	}
	return out
}

// Key is the L2 identity of a group of kernels (DESIGN_R4 §2.5.3).
type Key struct {
	Library, Version, Variant string
	// Arch is the device class the kernels run on, as kernel_impls rows name it (sm_90a, sm_100a).
	Arch      string
	CodeHash  string
	Toolchain string
}

func (k Key) String() string {
	return fmt.Sprintf("%s %s %s on %s (%s, %s)", k.Library, k.Version, k.Variant, k.Arch, k.Toolchain, k.CodeHash)
}

// Group is the kernels of one key.
type Group struct {
	Variant    string   `json:"variant"`
	Arch       string   `json:"arch"`
	Toolchain  string   `json:"toolchain"`
	CodeHash   string   `json:"code_hash"`
	HashInputs []string `json:"hash_inputs"`
	Kernels    []Kernel `json:"kernels"`
}

// Census counts every kernel of the wheel for a device class and compiled arch, claimed or not,
// so a reader knows what the committed groups leave out.
type Census struct {
	Arch     string `json:"arch"`
	Compiled string `json:"compiled"`
	Kernels  int    `json:"kernels"`
	Claimed  int    `json:"claimed"`
	PTX      int    `json:"ptx_entries,omitempty"`
}

// File is one library version's committed facts.
type File struct {
	Kind      string   `json:"kind"`
	Library   string   `json:"library"`
	Version   string   `json:"version"`
	Wheel     Wheel    `json:"wheel"`
	PinnedBy  []string `json:"pinned_by"`
	Extractor string   `json:"extractor"`
	Census    []Census `json:"census"`
	Groups    []Group  `json:"groups"`
}

// Key returns the group's key in the file.
func (f *File) Key(g Group) Key {
	return Key{Library: f.Library, Version: f.Version, Variant: g.Variant, Arch: g.Arch, CodeHash: g.CodeHash, Toolchain: g.Toolchain}
}

// DeviceRuns reports whether a device of class device (sm_90a, sm_100a) runs a cubin compiled
// for arch: the same major and minor, where a plain or family (f) target runs on every device of
// the family and an arch-specific (a) target only on its own (CUDA Programming Guide,
// "Feature Availability": arch-specific and family-specific features).
func DeviceRuns(device, arch string) bool {
	d := strings.TrimRight(device, "af")
	a := strings.TrimRight(arch, "af")
	if d != a {
		return false
	}
	return !strings.HasSuffix(arch, "a") || arch == device
}

// BinaryHashInputs are the hash inputs of a kernel shipped in a wheel: the wheel and the members
// that hold its cubins.
func BinaryHashInputs(w Wheel, members []string) []string {
	in := []string{fmt.Sprintf("wheel %s sha256:%s", w.File, w.SHA256)}
	for _, m := range members {
		in = append(in, "member "+m)
	}
	sort.Strings(in)
	return in
}

// CodeHash is kernelimpls.CodeHash for a binary-basis row.
func CodeHash(library, variant, device string, inputs []string) string {
	return kernelimpls.CodeHash(kernelimpls.HashBinary, library, variant, device, inputs)
}

// FileName is the facts file's stem.
func (m ManifestLibrary) FileName() string {
	if m.Name != "" {
		return m.Name
	}
	return m.Library + "-" + m.Version
}

// LoadManifest reads and checks the manifest.
func LoadManifest(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := check.DecodeStrict(path, raw, &m); err != nil {
		return nil, err
	}
	if m.Kind != ManifestKind {
		return nil, fmt.Errorf("%s: kind %q, want %q", path, m.Kind, ManifestKind)
	}
	return &m, nil
}

// Ext is the facts files' extension: gzip-compressed canonical JSON (the JSON is about 25 times
// the compressed size).
const Ext = ".json.gz"

// ReadData returns a facts file's JSON, decompressing a file whose name ends in .gz.
func ReadData(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil || !strings.HasSuffix(path, ".gz") {
		return raw, err
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defer func() { _ = z.Close() }()
	out, err := io.ReadAll(io.LimitReader(z, maxFactsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(out) > maxFactsBytes {
		return nil, fmt.Errorf("%s: more than %d bytes of JSON", path, maxFactsBytes)
	}
	return out, nil
}

const maxFactsBytes = 1 << 30

// WriteData writes a facts file's JSON gzip-compressed, with no name or time in the header so the
// bytes depend on the JSON alone.
func WriteData(path string, data []byte) error {
	var b bytes.Buffer
	z, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		return err
	}
	if _, err := z.Write(data); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}

// LoadFile reads one facts file and checks it is self-consistent: the kind, every group's code
// hash recomputed from its inputs, sorted unique groups.
func LoadFile(path string) (*File, error) {
	raw, err := ReadData(path)
	if err != nil {
		return nil, err
	}
	var f File
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if f.Kind != FileKind {
		return nil, fmt.Errorf("%s: kind %q, want %q", path, f.Kind, FileKind)
	}
	seen := map[Key]bool{}
	for _, g := range f.Groups {
		if want := CodeHash(f.Library, g.Variant, g.Arch, g.HashInputs); g.CodeHash != want {
			return nil, fmt.Errorf("%s: group %s on %s: code hash %s, its inputs give %s", path, g.Variant, g.Arch, g.CodeHash, want)
		}
		k := f.Key(g)
		if seen[k] {
			return nil, fmt.Errorf("%s: group %s twice", path, k)
		}
		seen[k] = true
	}
	return &f, nil
}

// Table is every committed facts file, indexed by key.
type Table struct {
	Files  []*File
	groups map[Key]*Group
}

// Load reads every facts file (*.json.gz) in dir.
func Load(dir string) (*Table, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*"+Ext))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	t := &Table{groups: map[Key]*Group{}}
	for _, p := range paths {
		f, err := LoadFile(p)
		if err != nil {
			return nil, err
		}
		t.Files = append(t.Files, f)
		for i := range f.Groups {
			t.groups[f.Key(f.Groups[i])] = &f.Groups[i]
		}
	}
	return t, nil
}

// Lookup returns the kernels of one key, or an error naming Layer 2.
func (t *Table) Lookup(k Key) ([]Kernel, error) {
	g, ok := t.groups[k]
	if !ok {
		return nil, fmt.Errorf("layer 2 (compiled facts): no facts for %s", k)
	}
	return g.Kernels, nil
}

// Find returns the keys of every group of a library version and variant on a device class,
// across toolchains, sorted.
func (t *Table) Find(library, version, variant, arch string) []Key {
	var out []Key
	for k := range t.groups {
		if k.Library == library && k.Version == version && k.Variant == variant && k.Arch == arch {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Toolchain < out[j].Toolchain })
	return out
}

// Keys lists every key, sorted.
func (t *Table) Keys() []Key {
	out := make([]Key, 0, len(t.groups))
	for k := range t.groups {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}
