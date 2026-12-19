package nccl

import "math"

// model is the per-communicator state ncclTopoTuneModel writes
// (src/graph/tuning.cc:243-618@v2.30.7-1). NCCL stores bandwidths and
// latencies as float; the port keeps float32 where NCCL uses float and
// float64 where it uses double, so rounding follows the source.
type model struct {
	t                Topology
	nRanks, nNodes   int
	compCapIdx       int
	bandwidths       [numFuncs][numAlgos][numProtos]float32
	latencies        [numFuncs][numAlgos][numProtos]float32
	maxThreads       [numAlgos][numProtos]int
	threadThresholds [numAlgos][numProtos]int64
}

// graphFor maps an algorithm to its graph, src/init.cc:980-981@v2.30.7-1:
// {tree, ring, collNetDirect, collNetChain, nvls, nvls, tree}.
func (t *Topology) graphFor(a Algorithm) *Graph {
	switch a {
	case AlgoRing:
		return &t.Ring
	case AlgoNVLS, AlgoNVLSTree:
		return &t.NVLS
	default: // Tree, PAT (CollNet graphs are not modelled; their cells are disabled)
		return &t.Tree
	}
}

// log2i is log2Down for host code: -1 for 0, else floor(log2(n))
// (src/include/utils.h:56-58, src/include/bitops.h:292-321@v2.30.7-1).
func log2i(n int64) int64 {
	if n <= 0 {
		return -1
	}
	r := int64(-1)
	for n > 0 {
		n >>= 1
		r++
	}
	return r
}

// patEnable ports ncclPatEnable, src/graph/tuning.cc:216-223@v2.30.7-1,
// with NCCL_PAT_ENABLE at its default 2 (tuning.cc:215).
func (m *model) patEnable() bool {
	if m.t.CompCap < 60 { // tuning.cc:218
		return false
	}
	if m.nNodes != m.nRanks { // tuning.cc:220: PAT only supports 1 GPU per node
		return false
	}
	if m.t.NetDeviceOffload { // tuning.cc:221
		return false
	}
	return true // tuning.cc:222
}

// netOverhead ports getNetOverhead, src/graph/tuning.cc:228-233@v2.30.7-1,
// with NCCL_NET_OVERHEAD at its default -2 (tuning.cc:226).
func (m *model) netOverhead() float32 {
	if m.t.CPUArch == CPUArchX86 && m.t.CPUVendor == CPUVendorIntel { // tuning.cc:230
		return 1.0
	}
	if m.t.CPUArch == CPUArchX86 && m.t.CPUVendor == CPUVendorAMD { // tuning.cc:231
		return 2.0
	}
	return 1.0 // tuning.cc:232
}

// tuneModel ports ncclTopoTuneModel for nRanks > 1
// (src/graph/tuning.cc:243-618@v2.30.7-1) with every NCCL_* environment
// parameter at its default and CollNet disabled (config.collnetEnable 0).
func tuneModel(t Topology) *model {
	m := &model{t: t, nNodes: t.NNodes, nRanks: t.NNodes * t.RanksPerNode}

	// maxThreads, tuning.cc:244-257 (NCCL_NTHREADS/LL128_NTHREADS unset -> defaults).
	ringBwTimesCh := float32(t.Ring.BwIntra) * float32(t.Ring.NChannels)
	if float64(ringBwTimesCh) <= pciBW { // tuning.cc:245
		m.maxThreads[AlgoRing][ProtoSimple] = 256
	} else {
		m.maxThreads[AlgoRing][ProtoSimple] = simpleMaxNThreads
	}
	m.maxThreads[AlgoTree][ProtoSimple] = simpleMaxNThreads // tuning.cc:248-249
	for _, a := range []Algorithm{AlgoCollNetDirect, AlgoCollNetChain, AlgoNVLS, AlgoNVLSTree} {
		m.maxThreads[a][ProtoSimple] = maxNThreads // tuning.cc:250-252
	}
	m.maxThreads[AlgoRing][ProtoLL], m.maxThreads[AlgoTree][ProtoLL] = llMaxNThreads, llMaxNThreads             // tuning.cc:253-254
	m.maxThreads[AlgoRing][ProtoLL128], m.maxThreads[AlgoTree][ProtoLL128] = ll128MaxNThreads, ll128MaxNThreads // tuning.cc:255-257
	// PAT maxThreads stays 0 (never assigned in tuning.cc; comm is calloc'd).

	nNodes, nRanks := m.nNodes, m.nRanks
	cc := t.CompCap
	// compCapIndex, tuning.cc:263-266.
	switch {
	case cc >= 100:
		m.compCapIdx = compCapBlackwell
	case cc >= 90:
		m.compCapIdx = compCapHopper
	case cc >= 80:
		m.compCapIdx = compCapAmpere
	default:
		m.compCapIdx = compCapVolta
	}
	index2 := 2 // tuning.cc:267
	if nNodes <= 2 {
		index2 = nNodes - 1
	}
	// index1, tuning.cc:269-271: GPU type on one node, CPU type on many.
	index1 := 0
	if nNodes == 1 {
		index1 = m.compCapIdx
	} else if t.CPUVendor == CPUVendorAMD || t.CPUVendor == CPUVendorMixed {
		index1 = 1
	}
	llMaxBw := llMaxBws[index1][index2]                               // tuning.cc:272
	perChMaxTreeBw := perChMaxTreeBws[m.compCapIdx][index2]           // tuning.cc:273
	perChMaxRingLL128Bw := perChMaxRingLL128Bws[m.compCapIdx][index2] // tuning.cc:274
	perChMaxTreeLL128Bw := perChMaxTreeLL128Bws[m.compCapIdx][index2] // tuning.cc:275
	perChMaxNVLSTreeBw := perChMaxNVLSTreeBws[m.compCapIdx][index2]   // tuning.cc:276

	hwLat := hwLatencies
	if t.CPUArch == CPUArchPower { // tuning.cc:278-280
		hwLat[hwPCI][AlgoTree][ProtoSimple] = hwLat[hwPCI][AlgoRing][ProtoSimple]
	}
	ppn := float32(nRanks) / float32(nNodes) // tuning.cc:281

	// intraHw / hw, tuning.cc:283-286. typeIntra is compared with LINK_NVL (=1 = PATH_NVL).
	var intraHw, hw [numAlgos]int
	for a := Algorithm(0); a < numAlgos; a++ {
		intraHw[a] = hwPCI
		if t.graphFor(a).TypeIntra == PathNVL {
			intraHw[a] = hwNVLink
		}
		hw[a] = hwNet
		if nNodes == 1 {
			hw[a] = intraHw[a]
		}
	}

	for coll := 0; coll < numFuncs; coll++ {
		// nsteps, tuning.cc:289-291.
		nsteps := nRanks
		if coll == funcAllReduce {
			nsteps = 2 * (nRanks - 1)
		} else if coll == funcReduceScatter || coll == funcAllGather {
			nsteps = nRanks - 1
		}
		for a := Algorithm(0); a < numAlgos; a++ {
			if (coll == funcBroadcast || coll == funcReduce) && a != AlgoRing { // tuning.cc:294
				continue
			}
			if (coll == funcReduceScatter || coll == funcAllGather) && a != AlgoPAT && a != AlgoRing &&
				a != AlgoNVLS && a != AlgoCollNetDirect { // tuning.cc:295-297
				continue
			}
			if coll == funcAllReduce && a == AlgoPAT { // tuning.cc:298
				continue
			}
			if a == AlgoCollNetDirect || a == AlgoCollNetChain {
				// Not modelled: collnetEnable == 0 zeroes these cells at
				// tuning.cc:504-506,538, so their bandwidth stays 0.
				continue
			}
			g := t.graphFor(a)
			for p := Protocol(0); p < numProtos; p++ {
				if (a == AlgoNVLS || a == AlgoNVLSTree) && p != ProtoSimple { // tuning.cc:301
					continue
				}
				if (coll == funcReduceScatter || coll == funcAllGather) && a == AlgoPAT &&
					(p != ProtoSimple || !m.patEnable()) { // tuning.cc:302-304
					continue
				}
				// tuning.cc:306 (collnet term elided, see above).
				bw := float32(g.BwInter)
				if nNodes <= 2 {
					bw = float32(g.BwIntra)
				}
				if a == AlgoNVLSTree || a == AlgoNVLS { // tuning.cc:307-323
					if g.NChannels < 2 { // tuning.cc:309
						continue
					}
					nch := float32(g.NChannels)
					intraBw := float32(g.BwIntra) * nvlsEfficiency[m.compCapIdx] * (nch - 1) / nch // tuning.cc:311-312
					if coll == funcAllReduce {                                                     // tuning.cc:314-318
						intraBw *= 2.0
					} else {
						intraBw *= (ppn - 1) / ppn
					}
					interBw := float32(g.BwInter) // tuning.cc:320
					if nNodes <= 2 && a == AlgoNVLSTree {
						interBw *= 2
					}
					capBw := float32(math.MaxFloat32) // tuning.cc:321-322
					if a == AlgoNVLSTree {
						capBw = float32(perChMaxNVLSTreeBw)
					}
					bw = min(intraBw, interBw, capBw)
				}
				busBw := float32(g.NChannels) * bw // tuning.cc:324

				// Model refinements, tuning.cc:327-337 (double arithmetic, stored as float).
				nchD := float64(g.NChannels)
				if a == AlgoRing && p == ProtoLL { // tuning.cc:327
					busBw = float32(math.Min(llMaxBw, float64(busBw)*.5))
				}
				if a == AlgoRing && p == ProtoLL128 { // tuning.cc:328-329
					busBw = float32(math.Min(float64(busBw)*0.92, nchD*perChMaxRingLL128Bw))
				}
				if a == AlgoTree && coll == funcAllReduce { // tuning.cc:330-331
					busBw = float32(math.Min(float64(busBw)*.92, nchD*perChMaxTreeBw))
				}
				if a == AlgoTree && p == ProtoLL { // tuning.cc:332
					busBw = float32(math.Min(float64(busBw)*1.0/3.8, llMaxBw))
				}
				if a == AlgoTree && p == ProtoLL128 { // tuning.cc:333-335
					f := 120.0 / 128.0
					if nNodes == 1 {
						f = 7.0 / 9.0
					}
					busBw = float32(math.Min(float64(busBw)*f, nchD*perChMaxTreeLL128Bw))
				}
				if a == AlgoTree && t.TreePattern == TreePatternTree { // tuning.cc:336
					busBw = float32(float64(busBw) * .85)
				}
				if a == AlgoPAT { // tuning.cc:337
					busBw = float32(float64(busBw) * .75)
				}
				// tuning.cc:353-374: multi-node NVLS AllGather/ReduceScatter needs
				// CollNet (collnetEnable == 0 -> busBw = 0 at tuning.cc:364).
				if a == AlgoNVLS && p == ProtoSimple && (coll == funcAllGather || coll == funcReduceScatter) && nNodes > 1 {
					busBw = 0
				}
				// Bus BW -> algorithm BW, tuning.cc:377-382.
				if !(a != AlgoRing && (coll == funcAllGather || coll == funcReduceScatter)) {
					ratio := float32(1.0)
					if a == AlgoRing || a == AlgoNVLS || a == AlgoNVLSTree {
						ratio = float32(float64(ratio) * (1.0 * float64(nRanks)) / float64(nsteps))
					} else {
						ratio = float32(float64(ratio) * .5)
					}
					busBw *= ratio
				}
				m.bandwidths[coll][a][p] = busBw // tuning.cc:383

				// Latencies, tuning.cc:384-435.
				m.latencies[coll][a][p] = float32(baseLatencies[a][p]) // tuning.cc:384
				intraLat := float32(hwLat[intraHw[a]][a][p])           // tuning.cc:385
				var interLat float32                                   // tuning.cc:387-388
				if ppn == 1 {
					interLat = float32(hwLat[hwNet][AlgoTree][p])
				} else {
					interLat = float32(hwLat[hwNet][a][p])
				}
				interLat += float32(g.LatencyInterUs) // tuning.cc:389
				if p == ProtoSimple {                 // tuning.cc:391
					interLat += float32(g.LatencyInterUs)
				}
				switch a {
				case AlgoRing: // tuning.cc:393-413
					lat := float32(hwLat[hw[a]][a][p])
					if coll == funcReduce || coll == funcBroadcast {
						if g.SameChannels { // tuning.cc:396-397
							m.latencies[coll][a][p] += lat
						} else { // tuning.cc:399-401
							if p == ProtoSimple {
								lat = float32(hwLat[hw[a]][AlgoTree][p])
							}
							m.latencies[coll][a][p] += float32(nsteps) * lat
						}
					} else {
						var netOverhead float32 // tuning.cc:405-409
						if nNodes > 1 {
							netOverhead = m.netOverhead()
							if p == ProtoSimple {
								netOverhead *= 3
							}
						}
						intraLat = max(intraLat, netOverhead) // tuning.cc:410
						nInterSteps := 0                      // tuning.cc:411
						if nNodes > 1 {
							if coll == funcAllReduce {
								nInterSteps = 2 * (nNodes - 1)
							} else {
								nInterSteps = nNodes - 1
							}
						}
						m.latencies[coll][a][p] += float32(nsteps-nInterSteps)*intraLat + float32(nInterSteps)*interLat // tuning.cc:412
					}
				case AlgoTree: // tuning.cc:414-417
					if coll == funcAllReduce {
						m.latencies[coll][a][p] += 2 * (float32(nRanks/nNodes-1)*intraLat + float32(log2i(int64(nNodes)))*interLat)
					}
				case AlgoNVLS: // tuning.cc:424-426
					m.latencies[coll][a][p] = intraLat
					if nNodes > 1 {
						m.latencies[coll][a][p] += interLat
					}
				case AlgoNVLSTree: // tuning.cc:427-428
					m.latencies[coll][a][p] += intraLat + 2*float32(log2i(int64(nNodes)))*interLat
				case AlgoPAT: // tuning.cc:429-434 (interLat/3.5 is double)
					if coll == funcAllGather || coll == funcReduceScatter {
						add := float64(log2i(int64(nNodes)))*(float64(interLat)/3.5) + float64(nRanks)*2.8
						m.latencies[coll][a][p] = float32(float64(m.latencies[coll][a][p]) + add)
					}
				}
			}
		}
	}

	// Enable/disable, tuning.cc:440-541. NCCL_PROTO / NCCL_ALGO unset
	// (tuning.cc:453-462): every protocol enabled, LL128 = 2 ("decide"),
	// every algorithm enabled (tuning.cc:444-451).
	for c := 0; c < numFuncs; c++ {
		for a := Algorithm(0); a < numAlgos; a++ {
			algoOn := true
			if nNodes == 1 && a == AlgoNVLSTree { // tuning.cc:502
				algoOn = false
			}
			// tuning.cc:504-506 with collnetEnable == 0.
			if a == AlgoCollNetDirect || a == AlgoCollNetChain || (a == AlgoNVLS && nNodes > 1) {
				algoOn = false
			}
			g := t.graphFor(a)
			for p := Protocol(0); p < numProtos; p++ {
				pOn := true
				if p == ProtoLL128 { // tuning.cc:518-536
					// NCCL_LL128_C2C defaults to 1 (tuning.cc:235).
					if cc >= 90 { // tuning.cc:520-522
						pOn = pOn && g.TypeInter <= PathPXN
					} else { // tuning.cc:523-525
						pOn = pOn && g.TypeInter <= PathPXB
					}
					pOn = pOn && g.TypeIntra <= PathNVB // tuning.cc:531
					// tuning.cc:533: minCompCap == maxCompCap (homogeneous) -> true.
					// tuning.cc:534-535: CUDART_VERSION is 13.x for the cu13 wheel, so only cc < 70 disables.
					pOn = pOn && !(cc < 70)
				}
				if !pOn || !algoOn { // tuning.cc:537-538
					m.bandwidths[c][a][p] = 0
				}
			}
		}
	}

	// Thread thresholds, tuning.cc:588-595 (NCCL_THREAD_THRESHOLDS unset).
	for a := Algorithm(0); a < numAlgos; a++ {
		m.threadThresholds[a][ProtoLL] = llThreadThreshold
		m.threadThresholds[a][ProtoLL128] = ll128ThreadThreshold
		m.threadThresholds[a][ProtoSimple] = simpleThreadThreshold
	}
	m.threadThresholds[AlgoRing][ProtoLL] *= int64(nRanks)   // tuning.cc:593
	m.threadThresholds[AlgoCollNetDirect][ProtoSimple] = 512 // tuning.cc:594
	m.threadThresholds[AlgoCollNetChain][ProtoSimple] = 512  // tuning.cc:595
	return m
}

// algoTime ports ncclTopoGetAlgoTime, src/graph/tuning.cc:630-655@v2.30.7-1,
// with numPipeOps = 1 (one collective, no aggregation).
func (m *model) algoTime(coll int, a Algorithm, p Protocol, nBytes int64) float32 {
	bw := m.bandwidths[coll][a][p] // tuning.cc:632
	lat := m.latencies[coll][a][p] // tuning.cc:633
	if bw == 0 {                   // tuning.cc:635-638
		return -1.0
	}
	logSize := log2i(nBytes >> 6)                                               // tuning.cc:639
	if a == AlgoTree && coll == funcAllReduce && logSize >= 0 && logSize < 23 { // tuning.cc:640-642
		bw *= treeCorrectionFactor[p][logSize]
	}
	if a == AlgoNVLSTree && coll == funcAllReduce && logSize >= 0 && logSize < 24 &&
		m.t.CompCap >= 100 && m.t.CPUArch == CPUArchX86 { // tuning.cc:643-646
		bw *= treeCorrectionFactor[p][logSize]
	}
	if a == AlgoRing && p == ProtoSimple && m.nNodes > 1 && coll == funcAllReduce &&
		nBytes/int64(m.t.CommChannels*m.nRanks) >= 64 { // tuning.cc:647-650: plateau effect of ring
		f := 1.4
		if m.t.CompCap < 80 {
			f = 1.9
		}
		lat = float32(float64(lat) * f)
	}
	// tuning.cc:652-653: latCount = 1 for numPipeOps = 1 (Ring: numPipeOps;
	// others: DIVUP(1, NCCL_MAX_DEV_WORK_BATCH_COLLS) = 1).
	return lat*1 + float32(nBytes)/(1000*bw)
}
