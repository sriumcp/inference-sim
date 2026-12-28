// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 2).

package facts

import "fmt"

// BlockSparseCode names a Triton kernel of MiniMax-M3's block-sparse attention on compute capability 9.0 (vLLM 93d8f834
// vllm/models/minimax_m3/common/ops/sparse_attn.py and index_topk.py).
type BlockSparseCode uint8

// The kernels, with what tells their instantiations apart.
const (
	CodeAttend       BlockSparseCode = iota // _gqa_sparse_fwd_kernel: the padded query heads of a key-value head
	CodeAttendDecode                        // _gqa_sparse_decode_kernel: likewise, and whether the cache is fp8 (CacheFP8)
	CodeAttendMerge                         // _merge_topk_attn_out_kernel: the chunks merged
	CodeScore                               // _index_block_score_kernel: the query tile, and IndexFP8 where the index is fp8
	CodeScoreDecode                         // _decode_index_score_kernel: the index heads, the query tile and IndexFP8
	CodeTopK                                // _topk_index_kernel: the block tile
	CodeTopKPartial                         // _topk_index_partial_kernel: the block tile
	CodeTopKMerge                           // _topk_index_merge_kernel: the candidates sorted
)

// BlockSparseKernel is what one program (CTA) of a compiled instantiation runs: its warps, a thread's registers and its shared
// memory in bytes. Chain is the clocks of a warp from its first instruction to its last outside the main loop, in order and
// with the waits its assembler wrote; Issue the clocks its warps take an SM's issue slots; First and Step the same of the
// loop's first step and of every later one. Products is the tensor-core products a step waits for. Compiled by Triton 3.6.0
// as its launcher does, which makes a constant of an argument that is 1 and marks one that 16 divides.
type BlockSparseKernel struct {
	Warps, Regs, Smem, Chain, Issue, FirstChain, FirstIssue, StepChain, StepIssue, Products int64
}

type blockSparseKey struct {
	code BlockSparseCode
	a, b int64
}

// blockSparse is read from the kernels compiled for sm_90 by Triton 3.6.0, the version that release pins, and listed by
// nvdisasm 13.1: substrate/registry/experiments/invariance/lowering/m3_sparse_triton.py. Counts, no θ.
var blockSparse = map[blockSparseKey]BlockSparseKernel{
	{CodeAttend, 4, 0}:                 {Warps: 4, Regs: 188, Smem: 67588, Chain: 2442, Issue: 967, FirstChain: 2047, FirstIssue: 956, StepChain: 2047, StepIssue: 956},
	{CodeAttend, 8, 0}:                 {Warps: 4, Regs: 198, Smem: 69636, Chain: 2380, Issue: 935, FirstChain: 1995, FirstIssue: 948, StepChain: 1995, StepIssue: 948},
	{CodeAttend, 16, 0}:                {Warps: 4, Regs: 198, Smem: 73732, Chain: 2465, Issue: 1036, FirstChain: 2017, FirstIssue: 1007, StepChain: 2017, StepIssue: 1007},
	{CodeAttendDecode, 16, 0}:          {Warps: 4, Regs: 187, Smem: 73732, Chain: 2411, Issue: 1194, FirstChain: 2014, FirstIssue: 998, StepChain: 2014, StepIssue: 998},
	{CodeAttendDecode, 16, 1}:          {Warps: 4, Regs: 255, Smem: 40964, Chain: 2370, Issue: 1187, FirstChain: 4567, FirstIssue: 3226, StepChain: 4567, StepIssue: 3226},
	{CodeAttendMerge, 1, 0}:            {Warps: 4, Regs: 10, Chain: 462, Issue: 88},
	{CodeAttendMerge, 2, 0}:            {Warps: 4, Regs: 21, Smem: 1024, Chain: 677, Issue: 207},
	{CodeAttendMerge, 4, 0}:            {Warps: 4, Regs: 22, Smem: 2048, Chain: 794, Issue: 276},
	{CodeAttendMerge, 8, 0}:            {Warps: 4, Regs: 27, Smem: 2048, Chain: 923, Issue: 374},
	{CodeAttendMerge, 16, 0}:           {Warps: 4, Regs: 32, Smem: 2048, Chain: 1041, Issue: 454},
	{CodeScore, 64, 0}:                 {Warps: 4, Regs: 122, Smem: 82180, Chain: 1410, Issue: 628, FirstChain: 855, FirstIssue: 415, StepChain: 855, StepIssue: 415},
	{CodeTopK, 64, 0}:                  {Warps: 2, Regs: 48, Smem: 256, Chain: 1284, Issue: 106, FirstChain: 1832, FirstIssue: 435, StepChain: 2452, StepIssue: 568},
	{CodeTopK, 128, 0}:                 {Warps: 4, Regs: 56, Smem: 512, Chain: 1300, Issue: 259, FirstChain: 3096, FirstIssue: 1198, StepChain: 4096, StepIssue: 1531},
	{CodeTopK, 256, 0}:                 {Warps: 8, Regs: 64, Smem: 1024, Chain: 1361, Issue: 574, FirstChain: 3986, FirstIssue: 3196, StepChain: 5196, StepIssue: 3996},
	{CodeTopK, 512, 0}:                 {Warps: 8, Regs: 64, Smem: 2048, Chain: 1448, Issue: 692, FirstChain: 5577, FirstIssue: 6570, StepChain: 7129, StepIssue: 8138},
	{CodeTopKPartial, 64, 0}:           {Warps: 2, Regs: 53, Smem: 256, Chain: 878, Issue: 153, FirstChain: 1822, FirstIssue: 432, StepChain: 2431, StepIssue: 566},
	{CodeTopKPartial, 128, 0}:          {Warps: 4, Regs: 56, Smem: 512, Chain: 939, Issue: 350, FirstChain: 2921, FirstIssue: 1200, StepChain: 3890, StepIssue: 1535},
	{CodeTopKPartial, 256, 0}:          {Warps: 4, Regs: 64, Smem: 1024, Chain: 954, Issue: 352, FirstChain: 4365, FirstIssue: 2906, StepChain: 5481, StepIssue: 3452},
	{CodeTopKMerge, 16, 0}:             {Warps: 4, Regs: 31, Chain: 1095, Issue: 563},
	{CodeTopKMerge, 32, 0}:             {Warps: 4, Regs: 32, Chain: 1495, Issue: 787},
	{CodeTopKMerge, 64, 0}:             {Warps: 4, Regs: 48, Smem: 256, Chain: 2082, Issue: 1100},
	{CodeTopKMerge, 128, 0}:            {Warps: 4, Regs: 48, Smem: 512, Chain: 3147, Issue: 1466},
	{CodeTopKMerge, 256, 0}:            {Warps: 4, Regs: 56, Smem: 1024, Chain: 3812, Issue: 2805},
	{CodeScoreDecode, 1, 1}:            {Warps: 4, Regs: 71, Smem: 33044, Chain: 1172, Issue: 442, FirstChain: 897, FirstIssue: 220, StepChain: 897, StepIssue: 220},
	{CodeScoreDecode, 1, 2}:            {Warps: 4, Regs: 116, Smem: 33316, Chain: 1181, Issue: 502, FirstChain: 942, FirstIssue: 260, StepChain: 942, StepIssue: 260},
	{CodeScoreDecode, 1, 4}:            {Warps: 4, Regs: 96, Smem: 33860, Chain: 1179, Issue: 529, FirstChain: 850, FirstIssue: 261, StepChain: 850, StepIssue: 261},
	{CodeScoreDecode, 1, 8}:            {Warps: 4, Regs: 118, Smem: 34948, Chain: 1214, Issue: 524, FirstChain: 840, FirstIssue: 262, StepChain: 840, StepIssue: 262},
	{CodeScoreDecode, 2, 1}:            {Warps: 4, Regs: 80, Smem: 33316, Chain: 1161, Issue: 484, FirstChain: 904, FirstIssue: 234, StepChain: 904, StepIssue: 234},
	{CodeScoreDecode, 2, 2}:            {Warps: 4, Regs: 96, Smem: 33856, Chain: 1101, Issue: 519, FirstChain: 1168, FirstIssue: 249, StepChain: 1168, StepIssue: 249},
	{CodeScoreDecode, 2, 4}:            {Warps: 4, Regs: 96, Smem: 34944, Chain: 1165, Issue: 525, FirstChain: 1149, FirstIssue: 250, StepChain: 1149, StepIssue: 250},
	{CodeScoreDecode, 2, 8}:            {Warps: 4, Regs: 99, Smem: 69888, Chain: 1190, Issue: 537, FirstChain: 1001, FirstIssue: 421, StepChain: 1001, StepIssue: 421},
	{CodeScoreDecode, 4, 1}:            {Warps: 4, Regs: 96, Smem: 33860, Chain: 1165, Issue: 503, FirstChain: 945, FirstIssue: 248, StepChain: 945, StepIssue: 248},
	{CodeScoreDecode, 4, 2}:            {Warps: 4, Regs: 96, Smem: 34944, Chain: 1158, Issue: 516, FirstChain: 1166, FirstIssue: 244, StepChain: 1166, StepIssue: 244},
	{CodeScoreDecode, 4, 4}:            {Warps: 4, Regs: 99, Smem: 69888, Chain: 1187, Issue: 555, FirstChain: 1004, FirstIssue: 421, StepChain: 1004, StepIssue: 421},
	{CodeScoreDecode, 4, 8}:            {Warps: 4, Regs: 109, Smem: 74240, Chain: 1207, Issue: 555, FirstChain: 1123, FirstIssue: 469, StepChain: 1123, StepIssue: 469},
	{CodeScoreDecode, 1, 1 | IndexFP8}: {Warps: 4, Regs: 63, Smem: 16660, Chain: 1052, Issue: 282, FirstChain: 692, FirstIssue: 711, StepChain: 692, StepIssue: 711},
	{CodeScoreDecode, 1, 2 | IndexFP8}: {Warps: 4, Regs: 71, Smem: 16932, Chain: 1074, Issue: 355, FirstChain: 873, FirstIssue: 762, StepChain: 873, StepIssue: 762},
	{CodeScoreDecode, 1, 4 | IndexFP8}: {Warps: 4, Regs: 95, Smem: 17476, Chain: 1149, Issue: 388, FirstChain: 901, FirstIssue: 767, StepChain: 901, StepIssue: 767},
	{CodeScoreDecode, 1, 8 | IndexFP8}: {Warps: 4, Regs: 94, Smem: 18564, Chain: 1158, Issue: 406, FirstChain: 922, FirstIssue: 768, StepChain: 922, StepIssue: 768},
	{CodeScoreDecode, 2, 1 | IndexFP8}: {Warps: 4, Regs: 64, Smem: 16932, Chain: 1106, Issue: 339, FirstChain: 749, FirstIssue: 740, StepChain: 749, StepIssue: 740},
	{CodeScoreDecode, 2, 2 | IndexFP8}: {Warps: 4, Regs: 80, Smem: 17472, Chain: 1039, Issue: 376, FirstChain: 1076, FirstIssue: 744, StepChain: 1076, StepIssue: 744},
	{CodeScoreDecode, 2, 4 | IndexFP8}: {Warps: 4, Regs: 95, Smem: 18560, Chain: 1094, Issue: 407, FirstChain: 1195, FirstIssue: 750, StepChain: 1195, StepIssue: 750},
	{CodeScoreDecode, 2, 8 | IndexFP8}: {Warps: 4, Regs: 79, Smem: 35072, Chain: 1073, Issue: 367, FirstChain: 872, FirstIssue: 309, StepChain: 872, StepIssue: 309},
	{CodeScoreDecode, 4, 1 | IndexFP8}: {Warps: 4, Regs: 72, Smem: 17476, Chain: 1119, Issue: 355, FirstChain: 847, FirstIssue: 741, StepChain: 847, StepIssue: 741},
	{CodeScoreDecode, 4, 2 | IndexFP8}: {Warps: 4, Regs: 79, Smem: 18560, Chain: 1046, Issue: 389, FirstChain: 1087, FirstIssue: 748, StepChain: 1087, StepIssue: 748},
	{CodeScoreDecode, 4, 4 | IndexFP8}: {Warps: 4, Regs: 79, Smem: 35072, Chain: 1078, Issue: 371, FirstChain: 873, FirstIssue: 309, StepChain: 873, StepIssue: 309},
	{CodeScoreDecode, 4, 8 | IndexFP8}: {Warps: 4, Regs: 94, Smem: 37376, Chain: 1010, Issue: 381, FirstChain: 1027, FirstIssue: 419, StepChain: 1027, StepIssue: 419},
	{CodeScore, 64, IndexFP8}:          {Warps: 4, Regs: 155, Smem: 41220, Chain: 1192, Issue: 389, FirstChain: 1222, FirstIssue: 607, StepChain: 1222, StepIssue: 607},
}

// blockSparse100 is the same kernels compiled for sm_100, where the wider products are tcgen05's. They run on the decode
// rows of every vLLM release of MiniMax-M3 there, and on the prefill rows of those before indexer_msa.py's shared top-k.
var blockSparse100 = map[blockSparseKey]BlockSparseKernel{
	{CodeAttend, 4, 0}:                 {Warps: 4, Regs: 187, Smem: 67588, Chain: 2435, Issue: 984, FirstChain: 2027, FirstIssue: 902, StepChain: 2027, StepIssue: 902},
	{CodeAttend, 8, 0}:                 {Warps: 4, Regs: 193, Smem: 69636, Chain: 2681, Issue: 952, FirstChain: 1946, FirstIssue: 908, StepChain: 1946, StepIssue: 908},
	{CodeAttend, 16, 0}:                {Warps: 4, Regs: 196, Smem: 73732, Chain: 2474, Issue: 1053, FirstChain: 2055, FirstIssue: 1003, StepChain: 2055, StepIssue: 1003},
	{CodeAttendDecode, 16, 0}:          {Warps: 4, Regs: 183, Smem: 73732, Chain: 2337, Issue: 1250, FirstChain: 2090, FirstIssue: 1038, StepChain: 2090, StepIssue: 1038},
	{CodeAttendDecode, 16, 1}:          {Warps: 4, Regs: 255, Smem: 40964, Chain: 2340, Issue: 1193, FirstChain: 4065, FirstIssue: 3139, StepChain: 4065, StepIssue: 3139},
	{CodeAttendMerge, 1, 0}:            {Warps: 4, Regs: 10, Chain: 468, Issue: 87},
	{CodeAttendMerge, 2, 0}:            {Warps: 4, Regs: 21, Smem: 1024, Chain: 710, Issue: 205},
	{CodeAttendMerge, 4, 0}:            {Warps: 4, Regs: 22, Smem: 2048, Chain: 803, Issue: 274},
	{CodeAttendMerge, 8, 0}:            {Warps: 4, Regs: 27, Smem: 2048, Chain: 990, Issue: 372},
	{CodeAttendMerge, 16, 0}:           {Warps: 4, Regs: 32, Smem: 2048, Chain: 1041, Issue: 459},
	{CodeScore, 64, 0}:                 {Warps: 4, Regs: 127, Smem: 82196, Chain: 2098, Issue: 916, FirstChain: 1743, FirstIssue: 852, StepChain: 1759, StepIssue: 859},
	{CodeTopK, 64, 0}:                  {Warps: 2, Regs: 48, Smem: 256, Chain: 1299, Issue: 105, FirstChain: 1820, FirstIssue: 434, StepChain: 2440, StepIssue: 568},
	{CodeTopK, 128, 0}:                 {Warps: 4, Regs: 56, Smem: 512, Chain: 1301, Issue: 259, FirstChain: 3094, FirstIssue: 1198, StepChain: 4094, StepIssue: 1531},
	{CodeTopK, 256, 0}:                 {Warps: 8, Regs: 64, Smem: 1024, Chain: 1367, Issue: 574, FirstChain: 3984, FirstIssue: 3196, StepChain: 5194, StepIssue: 3996},
	{CodeTopK, 512, 0}:                 {Warps: 8, Regs: 64, Smem: 2048, Chain: 1464, Issue: 692, FirstChain: 5888, FirstIssue: 6386, StepChain: 7530, StepIssue: 7912},
	{CodeTopKPartial, 64, 0}:           {Warps: 2, Regs: 53, Smem: 256, Chain: 881, Issue: 153, FirstChain: 1820, FirstIssue: 432, StepChain: 2429, StepIssue: 566},
	{CodeTopKPartial, 128, 0}:          {Warps: 4, Regs: 56, Smem: 512, Chain: 948, Issue: 350, FirstChain: 2919, FirstIssue: 1200, StepChain: 3888, StepIssue: 1535},
	{CodeTopKPartial, 256, 0}:          {Warps: 4, Regs: 64, Smem: 1024, Chain: 963, Issue: 352, FirstChain: 4357, FirstIssue: 2906, StepChain: 5478, StepIssue: 3451},
	{CodeTopKMerge, 16, 0}:             {Warps: 4, Regs: 31, Chain: 1073, Issue: 562},
	{CodeTopKMerge, 32, 0}:             {Warps: 4, Regs: 32, Chain: 1500, Issue: 787},
	{CodeTopKMerge, 64, 0}:             {Warps: 4, Regs: 48, Smem: 256, Chain: 2075, Issue: 1100},
	{CodeTopKMerge, 128, 0}:            {Warps: 4, Regs: 48, Smem: 512, Chain: 3150, Issue: 1466},
	{CodeTopKMerge, 256, 0}:            {Warps: 4, Regs: 48, Smem: 1024, Chain: 3857, Issue: 2756},
	{CodeScoreDecode, 1, 1}:            {Warps: 4, Regs: 71, Smem: 33044, Chain: 1198, Issue: 441, FirstChain: 879, FirstIssue: 216, StepChain: 879, StepIssue: 216},
	{CodeScoreDecode, 1, 2}:            {Warps: 4, Regs: 116, Smem: 33316, Chain: 1208, Issue: 501, FirstChain: 878, FirstIssue: 257, StepChain: 878, StepIssue: 257},
	{CodeScoreDecode, 1, 4}:            {Warps: 4, Regs: 108, Smem: 33860, Chain: 1224, Issue: 528, FirstChain: 803, FirstIssue: 256, StepChain: 803, StepIssue: 256},
	{CodeScoreDecode, 1, 8}:            {Warps: 4, Regs: 118, Smem: 34948, Chain: 1264, Issue: 523, FirstChain: 814, FirstIssue: 257, StepChain: 814, StepIssue: 257},
	{CodeScoreDecode, 2, 1}:            {Warps: 4, Regs: 80, Smem: 33316, Chain: 1187, Issue: 483, FirstChain: 872, FirstIssue: 229, StepChain: 872, StepIssue: 229},
	{CodeScoreDecode, 2, 2}:            {Warps: 4, Regs: 96, Smem: 33856, Chain: 1159, Issue: 518, FirstChain: 1115, FirstIssue: 245, StepChain: 1115, StepIssue: 245},
	{CodeScoreDecode, 2, 4}:            {Warps: 4, Regs: 96, Smem: 34944, Chain: 1183, Issue: 523, FirstChain: 1115, FirstIssue: 245, StepChain: 1115, StepIssue: 245},
	{CodeScoreDecode, 2, 8}:            {Warps: 4, Regs: 163, Smem: 69904, Chain: 2672, Issue: 926, FirstChain: 1917, FirstIssue: 695, StepChain: 1976, StepIssue: 708},
	{CodeScoreDecode, 4, 1}:            {Warps: 4, Regs: 96, Smem: 33860, Chain: 1199, Issue: 502, FirstChain: 883, FirstIssue: 245, StepChain: 883, StepIssue: 245},
	{CodeScoreDecode, 4, 2}:            {Warps: 4, Regs: 96, Smem: 34944, Chain: 1190, Issue: 514, FirstChain: 1113, FirstIssue: 240, StepChain: 1113, StepIssue: 240},
	{CodeScoreDecode, 4, 4}:            {Warps: 4, Regs: 128, Smem: 69904, Chain: 2699, Issue: 882, FirstChain: 1643, FirstIssue: 626, StepChain: 1702, StepIssue: 639},
	{CodeScoreDecode, 4, 8}:            {Warps: 4, Regs: 139, Smem: 74256, Chain: 2570, Issue: 875, FirstChain: 2105, FirstIssue: 881, StepChain: 2121, StepIssue: 888},
	{CodeScoreDecode, 1, 1 | IndexFP8}: {Warps: 4, Regs: 63, Smem: 16660, Chain: 1090, Issue: 281, FirstChain: 628, FirstIssue: 709, StepChain: 628, StepIssue: 709},
	{CodeScoreDecode, 1, 2 | IndexFP8}: {Warps: 4, Regs: 71, Smem: 16932, Chain: 1077, Issue: 353, FirstChain: 831, FirstIssue: 758, StepChain: 831, StepIssue: 758},
	{CodeScoreDecode, 1, 4 | IndexFP8}: {Warps: 4, Regs: 96, Smem: 17476, Chain: 1150, Issue: 382, FirstChain: 831, FirstIssue: 768, StepChain: 831, StepIssue: 768},
	{CodeScoreDecode, 1, 8 | IndexFP8}: {Warps: 4, Regs: 96, Smem: 18564, Chain: 1190, Issue: 399, FirstChain: 849, FirstIssue: 770, StepChain: 849, StepIssue: 770},
	{CodeScoreDecode, 2, 1 | IndexFP8}: {Warps: 4, Regs: 64, Smem: 16932, Chain: 1142, Issue: 338, FirstChain: 688, FirstIssue: 737, StepChain: 688, StepIssue: 737},
	{CodeScoreDecode, 2, 2 | IndexFP8}: {Warps: 4, Regs: 80, Smem: 17472, Chain: 1033, Issue: 375, FirstChain: 1039, FirstIssue: 735, StepChain: 1039, StepIssue: 735},
	{CodeScoreDecode, 2, 4 | IndexFP8}: {Warps: 4, Regs: 96, Smem: 18560, Chain: 1110, Issue: 403, FirstChain: 1141, FirstIssue: 753, StepChain: 1141, StepIssue: 753},
	{CodeScoreDecode, 2, 8 | IndexFP8}: {Warps: 4, Regs: 118, Smem: 35088, Chain: 2581, Issue: 742, FirstChain: 1837, FirstIssue: 683, StepChain: 1896, StepIssue: 696},
	{CodeScoreDecode, 4, 1 | IndexFP8}: {Warps: 4, Regs: 72, Smem: 17476, Chain: 1143, Issue: 354, FirstChain: 779, FirstIssue: 738, StepChain: 779, StepIssue: 738},
	{CodeScoreDecode, 4, 2 | IndexFP8}: {Warps: 4, Regs: 79, Smem: 18560, Chain: 1071, Issue: 388, FirstChain: 1051, FirstIssue: 737, StepChain: 1051, StepIssue: 737},
	{CodeScoreDecode, 4, 4 | IndexFP8}: {Warps: 4, Regs: 103, Smem: 35088, Chain: 2532, Issue: 636, FirstChain: 1511, FirstIssue: 552, StepChain: 1570, StepIssue: 565},
	{CodeScoreDecode, 4, 8 | IndexFP8}: {Warps: 4, Regs: 111, Smem: 37392, Chain: 2411, Issue: 641, FirstChain: 1970, FirstIssue: 860, StepChain: 1986, StepIssue: 867},
	{CodeScore, 64, IndexFP8}:          {Warps: 4, Regs: 127, Smem: 41236, Chain: 1757, Issue: 598, FirstChain: 1577, FirstIssue: 845, StepChain: 1593, StepIssue: 852},
}

// IndexFP8 is added to a scoring kernel's second parameter where the queries and the cached index keys are fp8 (e4m3).
const IndexFP8 = 1 << 8

// CacheFP8 is CodeAttendDecode's second parameter where the cache is fp8 (USE_FP8).
const CacheFP8 = 1

// BlockSparse is instantiation (a, b) of code for compute capability 10.0 (cc10) or 9.0; one that was not compiled is an error.
func BlockSparse(code BlockSparseCode, a, b int64, cc10 bool) (BlockSparseKernel, error) {
	table, arch := blockSparse, "sm_90"
	if cc10 {
		table, arch = blockSparse100, "sm_100"
	}
	k, ok := table[blockSparseKey{code, a, b}]
	if !ok {
		return k, fmt.Errorf("layer 2 (compiled facts): block-sparse kernel %d is not compiled for %s at (%d, %d)", code, arch, a, b)
	}
	return k, nil
}
