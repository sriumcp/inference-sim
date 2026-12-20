// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 2, §2.5.2-3). The fact fields are those of the provisional facts package at ec920abe8,
// keyed by the full identity of a kernel_impls row (W2 review findings 6 and 12).

// Package facts is Layer 2 of the layered step-pricing core: compiled facts. A kernel instance's
// registers, shared memory, threads, pipeline stages, spills, MMA kind and main-loop
// instruction counts are extracted mechanically (from shipped binaries and compiled sources,
// DESIGN_R4 §8.0) and committed as data in the registry (W4). They are looked up by the full
// identity of the kernel_impls row that names the kernel (library, version, variant, arch, source
// hash and toolchain, the BLIS VAL-8 key and the build that produced the binary) and by the
// instance within it. They are counts, never times.
package facts

import (
	"fmt"
	"regexp"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
)

// Row is the identity of one kernel_impls row (kernelimpls.Implementation): what a launch runs.
// Every field is part of every Layer 2 key; nothing else is (DESIGN_R4 §2.5.3).
type Row struct {
	Library, Version, Variant string
	// Arch is the row's target architecture in the toolchain's form, such as sm_90a.
	Arch string
	// CodeHash is the hash of the kernel's source, or of the binary library, for Arch.
	CodeHash string
	// Toolchain is the compiler or CUDA toolkit the row's build used.
	Toolchain string
}

// RowOf is the identity of a kernel_impls row.
func RowOf(impl kernelimpls.Implementation) Row {
	return Row{Library: impl.Library, Version: impl.LibraryVersion, Variant: impl.Variant, Arch: impl.TargetArch,
		CodeHash: impl.CodeHash, Toolchain: impl.Toolkit}
}

var archForm = regexp.MustCompile(`^sm_[0-9]+[a-z]?$`)

// Validate refuses a row the layered core cannot key: a field left empty (an unidentified build
// would share facts with every other unidentified build), or an Arch not in the sm_* form the
// kernel_impls rows use.
func (r Row) Validate() error {
	for name, v := range map[string]string{"library": r.Library, "version": r.Version, "variant": r.Variant,
		"arch": r.Arch, "code hash": r.CodeHash, "toolchain": r.Toolchain} {
		if v == "" {
			return fmt.Errorf("layer 2 (compiled facts): kernel row %s states no %s; the layered core keys every "+
				"fact by the row's full identity and refuses an unidentified build", r, name)
		}
	}
	if !archForm.MatchString(r.Arch) {
		return fmt.Errorf("layer 2 (compiled facts): kernel row %s: arch %q is not in the sm_* form", r, r.Arch)
	}
	return nil
}

func (r Row) String() string {
	return fmt.Sprintf("%s %s %s on %s (code %s, %s)", r.Library, r.Version, r.Variant, r.Arch, r.CodeHash, r.Toolchain)
}

// RowID is a row's index in the rows a deployment's operators name (op.Lowerer.Rows): an
// interned row, so a key on the price path holds an integer, not six strings.
type RowID int32

// KernelID names one kernel template of a row; ConfigID one of its compiled configurations.
type (
	KernelID uint32
	ConfigID uint32
)

// Key is what an instance's facts are keyed by: the row's full identity and the instance within
// the row.
type Key struct {
	Row    Row
	Kernel KernelID
	Config ConfigID
}

func (k Key) String() string {
	return fmt.Sprintf("row %s kernel %d config %d", k.Row, k.Kernel, k.Config)
}

// KeyOf is the key of instance inst of row.
func KeyOf(row Row, inst Instance) Key {
	return Key{Row: row, Kernel: inst.Kernel, Config: inst.Config}
}

// Instance is one compiled kernel instance and its launch parameters: what a dispatch rule
// (Layer 4) chooses and a motif (Layer 3) costs. Tile is the CTA tile (M, N, K), Stages the
// pipeline depth, Warps per CTA, Split the split-K or split-KV factor (1: none), Algo a
// library's algorithm or protocol selector (for a collective, NCCL's algorithm, NVLS among them).
type Instance struct {
	Kernel KernelID
	Config ConfigID
	Tile   [3]uint16
	Stages uint8
	Warps  uint8
	Split  uint16
	Algo   uint8
}

// MMAKind is the matrix instruction family a kernel's main loop issues.
type MMAKind uint8

// The MMA kinds. MMANone: the kernel issues no matrix instruction.
const (
	MMANone MMAKind = iota
	MMAWGMMA
	MMAMMASync
	MMAUMMA
)

// InstClass is a class of main-loop instruction counted in the compiled code.
type InstClass uint8

// The instruction classes counted per main-loop iteration.
const (
	InstMMA InstClass = iota
	InstFMA
	InstSFU
	InstLDS
	InstSTS
	InstLDG
	InstSTG
	InstBarrier
	// InstOther is every other main-loop instruction that takes an issue slot (integer, uniform,
	// address and branch instructions).
	InstOther
	NumInstClasses
)

// KernelFacts are the compiled facts of one kernel instance: counts only.
type KernelFacts struct {
	Regs, Smem, Threads uint32
	Stages, Spills      uint32
	MMA                 MMAKind
	Insts               [NumInstClasses]uint32
}

// Source is Layer 2's interface. A missing entry is an error naming the key, never a default.
type Source interface {
	Facts(k Key) (KernelFacts, error)
}

// Table is a Source over a fixed set of entries (what a committed facts file loads into). It
// is read-only once built, so one table is shared by every pricer.
type Table map[Key]KernelFacts

// Facts looks k up.
func (t Table) Facts(k Key) (KernelFacts, error) {
	f, ok := t[k]
	if !ok {
		return KernelFacts{}, fmt.Errorf("layer 2 (compiled facts): no facts for %s", k)
	}
	return f, nil
}
