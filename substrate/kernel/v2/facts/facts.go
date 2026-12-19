// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 2).

// Package facts is Layer 2 of the layered step model: compiled facts. A kernel instance's facts
// (registers, shared memory, threads, pipeline stages, spills, MMA kind, main-loop instruction
// counts by class) are extracted mechanically from the compiled code of a pinned library and
// looked up here by (kernel, config, library version, architecture). They are counts, never
// times (DESIGN_R4 §2.3).
package facts

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
)

// Lib names one library at one version (for example a flash-attention release), as a small
// number a Registry assigns. A version change is a new Lib: Layers 2 and 4 are keyed by it.
type Lib uint16

// KernelID names one kernel template of a library; ConfigID one of its compiled configurations.
type (
	KernelID uint32
	ConfigID uint32
)

// Key is what a kernel's facts are keyed by.
type Key struct {
	Lib    Lib
	Kernel KernelID
	Config ConfigID
	Arch   hw.Arch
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

// Source is Layer 2's interface: Facts(kernelID, config, lib, arch) -> KernelFacts. A missing
// entry is an error naming the key, never a default (DESIGN_R4 A16).
type Source interface {
	Facts(k Key) (KernelFacts, error)
}

// Table is a Source over a fixed set of entries (what a committed facts file loads into).
type Table map[Key]KernelFacts

// Facts looks k up.
func (t Table) Facts(k Key) (KernelFacts, error) {
	f, ok := t[k]
	if !ok {
		return KernelFacts{}, fmt.Errorf("layer 2 (compiled facts): no facts for kernel %d config %d of library %d on sm_%d",
			k.Kernel, k.Config, k.Lib, k.Arch)
	}
	return f, nil
}
