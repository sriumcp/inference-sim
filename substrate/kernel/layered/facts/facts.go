// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 2). The fact fields are those of the provisional facts package at ec920abe8, rekeyed onto
// the plan's kernel-implementation rows (DESIGN_R4 §10 findings 3, 15, 27).

// Package facts is Layer 2 of the layered step-pricing core: compiled facts. A kernel instance's
// registers, shared memory, threads, pipeline stages, spills, MMA kind and main-loop
// instruction counts are extracted mechanically (in CI, from compiled sources and shipped
// binaries) and committed as data under registry/kernelfacts/. They are looked up by the
// kernel_impls row's source hash, the architecture, the toolchain and the configuration: never
// by a library's name, so a fork is a different row. They are counts, never times.
package facts

import "fmt"

// KernelID names one kernel template of a row; ConfigID one of its compiled configurations.
type (
	KernelID uint32
	ConfigID uint32
)

// Key is what an instance's facts are keyed by: the plan's KernelImpl.CodeHash, the chip's
// compute capability ("9.0"), the plan's KernelImpl.Toolkit (CUDA, ptxas and flags) and the
// instance within the row.
type Key struct {
	CodeHash  string
	Arch      string
	Toolchain string
	Kernel    KernelID
	Config    ConfigID
}

func (k Key) String() string {
	return fmt.Sprintf("row %s kernel %d config %d on sm %s with %q", k.CodeHash, k.Kernel, k.Config, k.Arch, k.Toolchain)
}

// Instance is one compiled kernel instance and its launch parameters: what a dispatch rule
// (Layer 4) chooses and a motif (Layer 3) costs. Tile is the CTA tile (M, N, K), Stages the
// pipeline depth, Warps per CTA, Split the split-K or split-KV factor (1: none), Algo a
// library's algorithm or protocol selector.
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
