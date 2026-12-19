package nccl

// Tuner constants of NCCL v2.30.7-1, copied from source with their lines.
// Indexing: [algorithm][protocol] uses the Algorithm/Protocol values;
// [hw] is NCCL_HW_NVLINK/PCI/NET (src/include/plugin/nccl_tuner.h:45-47);
// [compCapIdx][scale] is Volta/Ampere/Hopper/Blackwell
// (nccl_tuner.h:50-53) by N1/N2/N4 node scale (tuning.cc:267).

const (
	hwNVLink = 0 // nccl_tuner.h:45
	hwPCI    = 1 // nccl_tuner.h:46
	hwNet    = 2 // nccl_tuner.h:47

	compCapVolta     = 0 // nccl_tuner.h:50
	compCapAmpere    = 1 // nccl_tuner.h:51
	compCapHopper    = 2 // nccl_tuner.h:52
	compCapBlackwell = 3 // nccl_tuner.h:53
)

// baseLatencies, src/graph/tuning.cc:150-155@v2.30.7-1 (us).
var baseLatencies = [numAlgos][numProtos]float64{
	{6.8, 14.0, 8.4}, {6.6, 14.0, 8.4}, // Tree, Ring
	{0, 0, 0}, {0, 0, 0}, // CollNet Direct, Chain
	{0, 0, 0}, {0, 0, 0}, // NVLS, NVLS Tree
	{8.0, 8.0, 8.0}, // PAT
}

// hwLatencies, src/graph/tuning.cc:157-175@v2.30.7-1 (us).
var hwLatencies = [3][numAlgos][numProtos]float64{
	{ // NVLINK, tuning.cc:159-162
		{0.6, 1.25, 4.0}, {0.6, 1.9, 3.4},
		{0, 0, 3.7}, {0, 0, 2.8},
		{0, 0, 25}, {0, 0, 25},
		{0, 0, 4.0},
	},
	{ // PCI, tuning.cc:165-168
		{1.0, 1.9, 4.0}, {1.0, 2.5, 5.7},
		{0, 0, 3.7}, {0, 0, 2.8},
		{0, 0, 0}, {0, 0, 0},
		{0, 0, 4.0},
	},
	{ // NET, tuning.cc:171-174
		{5.0, 8.5, 14}, {2.7, 4.0, 14.0},
		{0, 0, 31}, {0, 0, 30},
		{0, 0, 18}, {0, 0, 20.9},
		{0, 0, 14},
	},
}

// llMaxBws, src/graph/tuning.cc:178-183@v2.30.7-1 (GB/s).
var llMaxBws = [4][3]float64{
	{39.0, 39.0, 20.4},
	{87.7, 22.5, 19.0},
	{141.0, 45.0, 35.0},
	{2 * 141.0, 2 * 45.0, 2 * 35.0},
}

// perChMaxRingLL128Bws, src/graph/tuning.cc:185-190@v2.30.7-1.
var perChMaxRingLL128Bws = [4][3]float64{
	{20.0, 20.0, 20.0},
	{20.0, 20.0, 20.0},
	{36.7, 36.7, 36.7},
	{40.0, 40.0, 40.0},
}

// perChMaxTreeLL128Bws, src/graph/tuning.cc:192-197@v2.30.7-1.
var perChMaxTreeLL128Bws = [4][3]float64{
	{20.0, 20.0, 20.0},
	{20.0, 20.0, 20.0},
	{36.7, 36.7, 29.0},
	{55.6, 31.67, 20.0},
}

// perChMaxTreeBws, src/graph/tuning.cc:199-204@v2.30.7-1.
var perChMaxTreeBws = [4][3]float64{
	{26.5, 18.5, 10.0},
	{24.0, 23.6, 17.8},
	{38.7, 41.4, 36.0},
	{70.0, 42.8, 24.0},
}

// perChMaxNVLSTreeBws, src/graph/tuning.cc:206-211@v2.30.7-1.
var perChMaxNVLSTreeBws = [4][3]float64{
	{26.5, 18.5, 10.0},
	{24.0, 23.6, 17.8},
	{0.0, 57.7, 45.5},
	{0.0, 96.0, 80.0},
}

// nvlsEfficiency, src/graph/tuning.cc:139-144@v2.30.7-1 (float).
var nvlsEfficiency = [4]float32{0.0, 0.0, 0.85, 0.74}

// treeCorrectionFactor[proto][log2(nBytes>>6)],
// src/graph/tuning.cc:623-627@v2.30.7-1 (float).
var treeCorrectionFactor = [numProtos][24]float32{
	{1.0, 1.0, 1.0, 1.0, .9, .8, .7, .7, .7, .7, .6, .5, .4, .4, .5, .6, .7, .8, .9, 1.0, 1.0, 1.0, 1.0, 1.0},
	{1.0, 1.0, 1.0, 1.0, 1.0, .9, .8, .8, .8, .7, .6, .6, .6, .6, .6, .6, .8, .9, .9, .9, .9, 1.0, 1.0, 1.0},
	{.9, .9, .9, .9, .9, .9, .9, .8, .7, .6, .6, .5, .5, .5, .5, .6, .7, .8, .7, .7, .8, .9, .9, .9},
}

const (
	pciBW = 12.0 // PCI_BW, src/graph/topo.h:25@v2.30.7-1

	warpSize          = 32  // WARP_SIZE, src/include/device.h:90@v2.30.7-1
	maxNThreads       = 640 // NCCL_MAX_NTHREADS, device.h:93
	simpleMaxNThreads = 512 // NCCL_SIMPLE_MAX_NTHREADS, device.h:95
	llMaxNThreads     = 512 // NCCL_LL_MAX_NTHREADS, device.h:97
	ll128MaxNThreads  = 640 // NCCL_LL128_MAX_NTHREADS, device.h:114
	maxNVLSArity      = 32  // NCCL_MAX_NVLS_ARITY, device.h:213
	maxChannels       = 64  // MAXCHANNELS, device.h:91

	llThreadThreshold     = 8  // NCCL_LL_THREAD_THRESHOLD, src/include/comm.h:49@v2.30.7-1
	ll128ThreadThreshold  = 8  // NCCL_LL128_THREAD_THRESHOLD, comm.h:50
	simpleThreadThreshold = 64 // NCCL_SIMPLE_THREAD_THRESHOLD, comm.h:51

	// algoProtoIgnore is NCCL_ALGO_PROTO_IGNORE, src/include/plugin/nccl_tuner.h:43@v2.30.7-1.
	algoProtoIgnore float32 = -1.0
)
