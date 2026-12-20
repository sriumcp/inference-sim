// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §8.4).

// Package r3 reads the round-3 parity fixture (testdata/r3_gptoss_fixture.json.gz, written by
// substrate/registry/experiments/invariance/w4/fixtures.py from the pin recipe at θ r11a): every op's
// launches at every key a fixed batch set reaches, and each batch's step price. Test support only.
package r3

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// Launch is one launch row of the fixture (breadth/SCHEMA.md fields the waves form reads).
type Launch struct {
	Name             string  `json:"name"`
	Alt              float64 `json:"alt"`
	Grid, Occ, Units float64
	TCBF16           float64 `json:"u_tc_bf16"`
	TCFP8            float64 `json:"u_tc_fp8"`
	TCTF32           float64 `json:"u_tc_tf32"`
	CC               float64 `json:"u_cc"`
	SFU              float64 `json:"u_sfu"`
	Skew             float64 `json:"skew"`
	HBM              float64 `json:"hbm_bytes"`
	L2               float64 `json:"l2_bytes"`
	Dep              float64 `json:"dep"`
	Graph            float64 `json:"graph"`
	LinkBytes        float64 `json:"link_bytes"`
	LinkSteps        float64 `json:"link_steps"`
	NVLSBytes        float64 `json:"nvls_bytes"`
	NetBytes         float64 `json:"net_bytes"`
	NetSteps         float64 `json:"net_steps"`
	PCIeBytes        float64 `json:"pcie_bytes"`
	PCIeSteps        float64 `json:"pcie_steps"`
	CommSMs          float64 `json:"comm_sms"`
	MMAV2            float64 `json:"mma_v2"`
	ILP              float64 `json:"ilp"`
	HostOps          float64 `json:"host_ops"`
	UChain           float64 `json:"u_chain"`
	UMchain          float64 `json:"u_mchain"`
	UGdep            float64 `json:"u_gdep"`
	Smem             float64 `json:"smem_bytes"`
	Stream           float64 `json:"stream"`
}

// Work is the launch as a work vector.
func (l *Launch) Work() motif.Work {
	return motif.Work{Grid: l.Grid, Occ: l.Occ, Units: l.Units, TCBF16: l.TCBF16, TCFP8: l.TCFP8, TCTF32: l.TCTF32,
		CC: l.CC, SFU: l.SFU, Skew: l.Skew, HBM: l.HBM, L2: l.L2, Dep: l.Dep, Graph: l.Graph,
		LinkBytes: l.LinkBytes, LinkSteps: l.LinkSteps, NVLSBytes: l.NVLSBytes, NetBytes: l.NetBytes,
		NetSteps: l.NetSteps, PCIeBytes: l.PCIeBytes, PCIeSteps: l.PCIeSteps, CommSMs: l.CommSMs,
		MMAV2: l.MMAV2, ILP: l.ILP, HostOps: l.HostOps, UChain: l.UChain, UGdep: l.UGdep, UMchain: l.UMchain,
		Smem: l.Smem}
}

// Key is an op's key, flattened: a nested tuple (an attention call's choice) is spliced in place and
// a boolean is 1 or 0.
type Key []float64

// UnmarshalJSON flattens a key's nested arrays and booleans.
func (k *Key) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*k = (*k)[:0]
	for _, r := range raw {
		var f float64
		if json.Unmarshal(r, &f) == nil {
			*k = append(*k, f)
			continue
		}
		var t bool
		if json.Unmarshal(r, &t) == nil {
			*k = append(*k, map[bool]float64{true: 1}[t])
			continue
		}
		var sub Key
		if err := sub.UnmarshalJSON(r); err != nil {
			return err
		}
		*k = append(*k, sub...)
	}
	return nil
}

// Lowered is one op at one key and its launches.
type Lowered struct {
	Op       string   `json:"op"`
	Stage    string   `json:"stage"`
	Key      Key      `json:"key"`
	Launches []Launch `json:"launches"`
}

// OpPrice is an op's price in a step: its key, multiplicity and (G, H) per occurrence.
type OpPrice struct {
	Key  Key     `json:"key"`
	Rep  float64 `json:"rep"`
	G, H float64
}

// Step is one batch's price.
type Step struct {
	Batch   [][2]int `json:"batch"`
	T       float64  `json:"t"`
	Mode    string   `json:"mode"`
	G, H    float64
	Replays float64            `json:"replays"`
	Host    map[string]float64 `json:"host"`
	Ops     map[string]OpPrice `json:"ops"`
	Geo     map[string]any     `json:"geo"`
}

// Config is one tensor-parallel size.
type Config struct {
	TP      int            `json:"tp"`
	Cfg     map[string]any `json:"cfg"`
	Lowered []Lowered      `json:"lowered"`
	Steps   []Step         `json:"steps"`
}

// Fixture is the whole file.
type Fixture struct {
	Model, Recipe, Theta string
	Configs              []Config `json:"configs"`
}

// Load reads the fixture.
func Load(t testing.TB) *Fixture { return LoadFile(t, "r3_gptoss_fixture.json.gz") }

// LoadFile reads the fixture testdata/name (w4/fixtures.py --model ...).
func LoadFile(t testing.TB, name string) *Fixture {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	f, err := os.Open(filepath.Join(filepath.Dir(here), "..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var fx Fixture
	if err := json.NewDecoder(z).Decode(&fx); err != nil {
		t.Fatal(err)
	}
	return &fx
}

// Find is the lowering of op at key.
func (c *Config) Find(op string, key []float64) *Lowered {
	for i := range c.Lowered {
		l := &c.Lowered[i]
		if l.Op != op || len(l.Key) != len(key) {
			continue
		}
		same := true
		for j := range key {
			if l.Key[j] != key[j] {
				same = false
				break
			}
		}
		if same {
			return l
		}
	}
	return nil
}
