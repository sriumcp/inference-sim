// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

// Package exceptions holds every number that was measured for one kernel. A kernel's work is counted from its code and priced
// at the GPU's shared speeds; a kernel is an exception only where its code may not be read, and then all of it that is public
// is still counted, and one unknown is left: SM clocks for a unit of work, never a time and never a factor on a price.
//
// The number holds for the library it was fitted on and the sizes it was tested on. A price outside those sizes is marked
// extrapolated (motif.Work.Outside), and new timings of the kernel confirm or replace the number.
//
// internal/repocheck keeps a constant that is neither a count, a speed of the GPU nor an entry here off the pricing path.
package exceptions

import "github.com/inference-sim/inference-sim/substrate/contracts/kernel"

// Reason is why a kernel's work is not counted.
type Reason string

const (
	// ClosedLicense: the library ships as a binary whose license forbids reading its code. It is the one reason of All.
	ClosedLicense Reason = "the library is closed and its license forbids disassembly"
	// NotCounted is no reason: the code is public and its count is owed (Open).
	NotCounted Reason = "public code, not counted yet"
)

// Sizes is an inclusive range.
type Sizes struct{ Min, Max int64 }

func (s Sizes) holds(x int64) bool { return s.Min <= x && x <= s.Max }

// Exception is one kernel's measured number.
type Exception struct {
	Name    string
	Library string // and the version the number was fitted on
	Reason  Reason
	Clocks  float64 // SM clocks of one Unit
	Pieces  int64   // or, where what is closed is the library's choice, the pieces it cuts the depth into
	Unit    string
	M, N, K Sizes  // the sizes it was tested on: rows, outputs, inputs
	Fitted  string // the timings that set the number
	Tested  string // timings that did not, and the error there
}

// Covers says whether the number was tested at an M x N x K product.
func (e *Exception) Covers(m, n, k int64) bool { return e.M.holds(m) && e.N.holds(n) && e.K.holds(k) }

// Beyond is e where an M x N x K product lies outside the tested sizes, else nil (motif.Work.Outside).
func (e *Exception) Beyond(m, n, k int64) *Exception {
	if e.Covers(m, n, k) {
		return nil
	}
	return e
}

// Trust is what a price made with the number outside its tested sizes carries (design VAL-10).
func (e *Exception) Trust() kernel.Trust {
	return kernel.Trust{Rank: 3, Method: "calibrated", Flag: "extrapolated", Entry: e.Name}
}

// SGEMM is cuBLAS's fp32 product (torch.nn.functional.linear at torch's default matmul precision).
var SGEMM = Exception{
	Name: "cublas_sgemm", Library: "cuBLAS of CUDA 12.9 and 13.0", Reason: ClosedLicense,
	Clocks: 18000, Unit: "a call, before its products",
	M: Sizes{8, 16384}, N: Sizes{128, 384}, K: Sizes{2048, 8192},
	Fitted: "60 H200 rows of https://github.com/vllm-project/vllm/issues/63650; of eight forms the simplest that no other clearly beats on left-out shapes (5.5%)",
	Tested: "72 H200 rows of https://github.com/vllm-project/vllm/pull/61903: 6.8%; 10 H100 rows of the issue: 4.2%",
}

// SGEMMPieces is cuBLAS's own choice for one shape of that product on compute capability 10, MiniMax-M2's router: tiles of
// 64 rows by 64 outputs with the depth cut in Pieces.
var SGEMMPieces = Exception{
	Name: "cublas_sgemm_64x64", Library: "cuBLAS of CUDA 13.0", Reason: ClosedLicense,
	Pieces: 4, Unit: "a product",
	M: Sizes{17, 128}, N: Sizes{256, 256}, K: Sizes{3072, 3072},
	Fitted: "the kernel's name and the serving rates with and without it, https://github.com/vllm-project/vllm/pull/41332 and /38445",
	Tested: "elsewhere SGEMM's form, checked on GB200 at 256x7168 (tokenspeed PR 2064)",
}

// HGEMM is cuBLAS's bf16 product on compute capability 10. Its block start costs nothing the timings can see.
var HGEMM = Exception{
	Name: "cublas_bf16_step", Library: "cuBLAS of CUDA 13.0", Reason: ClosedLicense,
	Clocks: 120, Unit: "a 64-deep step of a block whose product and loads take less",
	M: Sizes{1, 8192}, N: Sizes{128, 16384}, K: Sizes{128, 16384},
	Fitted: "B200 rows of AISimulate's gemm table (vllm 0.25.0) with N and K powers of two from 256 to 16,384",
	Tested: "the other rows: B200 8.0%, B300 7.3%, GB200 7.7%, GB300 7.2%",
}

// The public kernels still priced by a form fitted to their own timings (motif/trtform/form.go). No recorded run uses either.
var (
	ChunkRule = Exception{Name: "flashinfer_chunk_gated_delta_rule", Library: "flashinfer 0.6.18", Reason: NotCounted}
	LatentFA4 = Exception{Name: "flash_attention_4_latent_prefill", Library: "flash-attn 4 of vLLM 0.25.0", Reason: NotCounted}
)

// Open is the count that is owed. A price that uses one is always marked extrapolated. The list only shrinks: a new kernel is
// counted, or it is an exception with its reason.
var Open = []*Exception{&ChunkRule, &LatentFA4}

// All is every exception. Nothing else on the pricing path may be measured for one kernel.
var All = []*Exception{&SGEMM, &SGEMMPieces, &HGEMM}
