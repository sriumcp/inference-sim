package kernelfacts

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Nvjet is what a cuBLAS nvjet kernel's name states. cuBLAS 13 generates these kernels at run
// time (NVRTC) and ships no cubin for them; libcublasLt.so.13 formats the name from the
// configuration it chose, with the .rodata format string
//
//	nvjet_sm%d_%s_%dx%d_%dx%d_%dx%d%s%s%s%s_%c_%s...%s_%c%c%c
//
// so the name is the only fact of the closed library's choice: the arch, the type code, the
// CTA tile (M x N), the K tile and pipeline stages, the cluster shape and its suffixes ("f",
// "_2cta"), the rasterisation ('h' or 'v'), the epilogue and scheduling flags, and the three
// operand layouts.
type Nvjet struct {
	SM                 int
	Types              string // "tst", "hsh", "tss", "qqtst" (fp8 A, B), "oohsh" (fp4 A, B), ...
	TileM, TileN       int
	TileK, Stages      int
	ClusterM, ClusterN int
	ClusterSuffix      string // "", "f", "_2cta", "f_2cta"
	Raster             byte
	Flags              []string // "bz", "splitK", "coopA", "bias", "Avec16UE4M3", ...
	Layout             string   // three of N/T
}

var nvjetRx = regexp.MustCompile(`^nvjet_sm(\d+)_([a-z0-9]+)_(\d+)x(\d+)_(\d+)x(\d+)_(\d+)x(\d+)([a-z0-9_]*?)_([hv])_([A-Za-z0-9_]*?)_?([NT]{3})$`)

// ParseNvjet reads an nvjet kernel name.
func ParseNvjet(name string) (Nvjet, error) {
	m := nvjetRx.FindStringSubmatch(name)
	if m == nil {
		return Nvjet{}, fmt.Errorf("%q is not an nvjet kernel name", name)
	}
	n := Nvjet{Types: m[2], ClusterSuffix: m[9], Raster: m[10][0], Layout: m[12]}
	for i, p := range []*int{&n.SM, nil, &n.TileM, &n.TileN, &n.TileK, &n.Stages, &n.ClusterM, &n.ClusterN} {
		if p == nil {
			continue
		}
		v, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Nvjet{}, fmt.Errorf("%q: %w", name, err)
		}
		*p = v
	}
	if m[11] != "" {
		n.Flags = strings.Split(m[11], "_")
	}
	if _, ok := operandBytes[n.inputType()]; !ok {
		return Nvjet{}, fmt.Errorf("%q: operand type code %q is not known", name, n.Types)
	}
	return n, nil
}

// operandBytes is the size of one element of each operand type code: t bf16, h fp16, s fp32,
// q fp8, o fp4 (half a byte, so the table holds bits).
var operandBytes = map[byte]int{'t': 16, 'h': 16, 's': 32, 'q': 8, 'o': 4, 'd': 64}

// inputType is the A/B operand type: the leading pair of a five-letter code (qqtst: fp8 inputs,
// bf16 output), else the first letter of the three (tst: bf16 inputs).
func (n Nvjet) inputType() byte { return n.Types[0] }

// TwoCTA is a tile that a pair of CTAs computes together (the "_2cta" suffix, SM100).
func (n Nvjet) TwoCTA() bool { return strings.HasSuffix(n.ClusterSuffix, "2cta") }

// EstimatedSmem is the shared memory the main loop's pipeline holds, by rule: Stages buffers of
// one (TileM + TileN) x TileK slab of A and B at the operand width; a CTA pair splits the slab.
// It omits the epilogue and barrier space, so it is a lower bound, and it is estimated: no cubin
// states it.
func (n Nvjet) EstimatedSmem() int {
	bits := n.Stages * (n.TileM + n.TileN) * n.TileK * operandBytes[n.inputType()]
	if n.TwoCTA() {
		bits /= 2
	}
	return bits / 8
}
