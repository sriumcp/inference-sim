// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// step-IR evaluator. A step IR is one deployment's step model lowered once by step/stepir.py:
// priced tables over the token and request counts for every count-keyed op, the constants of the
// attention ops' closed forms, and the composition rule. Pricing a step is the recipe geometry
// from the batch's aggregates, table lookups, the closed-form ops and the composition, with no
// allocation. Not a supported surface.

// Package expstep evaluates a step IR (experiment only).
package expstep

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"reflect"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// Version is the IR format this evaluator reads (step/IR.md).
const Version = 2

// EvaluatorDigest is stepir.evaluator_digest() of the breadth/launch.py waves evaluator waves.go implements
// (testdata/launch_fixture.json carries the digest it was generated with; TestEvaluatorFixture checks both).
const EvaluatorDigest = "9741512be5d294cc27eb7064b897738e71b57566e806546a8d3ae7fe9b4f3524"

const (
	modeFull = iota
	modePiecewise
	modeEager
)

// Model is a loaded step IR.
type Model struct {
	path, sha string
	init      map[string]any

	q, mnbt, mns, maxCap, decMax int
	fullG, fullH, tG, tH         []float64
	bpwG, bpwH, begG, begH       []float64
	replays                      [3]float64
	chain                        [][2]float64
	update                       [2]float64
	tPy, tDrv                    float64
	pyops                        [3]float64
	e                            coefs
	decSizes, tokSizes           []int
	// ops are the closed-form ops (attention families, 2-D count ops) in the IR's order; inFull[i]
	// says op i is priced in FULL mode too (a context-keyed op), else FULL mode has it in fullG/H.
	ops    []Op
	inFull []bool

	// g is the step geometry's scratch (an Op's price takes it by pointer; a local would escape)
	g geo

	// the last batch priced (the engine asks for each batch twice: StepTime and StageTimes)
	last  [][2]int
	lastT float64

	// trace, set only by composer_parity_test.go, receives each piece of the step as price
	// composes it: the batch tables' device and host (lanes 0 and 1), then each operator's device
	// and host shares, then the host's replay and framework-op terms, the chain (lane 1) and the
	// update (lane 2). It never changes a price.
	trace func(lane int, x float64)
}

// Path and SHA256 identify the file the model was read from.
func (m *Model) Path() string   { return m.path }
func (m *Model) SHA256() string { return m.sha }

type irFile struct {
	Version int            `json:"version"`
	Kind    string         `json:"kind"`
	Init    map[string]any `json:"init"`
	Cfg     struct {
		Q          int   `json:"q"`
		MNBT       int   `json:"mnbt"`
		MNS        int   `json:"mns"`
		MaxCapture int   `json:"max_capture"`
		DecMaxReqs int   `json:"dec_max_reqs"`
		SpecK      int   `json:"spec_k"`
		Breakable  bool  `json:"breakable"`
		NL         int   `json:"nl"`
		DecSizes   []int `json:"dec_sizes"`
		TokSizes   []int `json:"tok_sizes"`
	} `json:"cfg"`
	Generator struct {
		Evaluator string `json:"evaluator"`
	} `json:"generator"`
	Coef    map[string]float64 `json:"coef"`
	Chip    map[string]float64 `json:"chip"`
	Compose struct {
		TPyop   float64            `json:"t_pyop"`
		THost   float64            `json:"t_host"`
		TDrv    *float64           `json:"t_drv"`
		PyOps   map[string]float64 `json:"pyops"`
		Replays map[string]float64 `json:"replays"`
		Chain   [][2]float64       `json:"chain"`
		Update  [2]float64         `json:"update"`
	} `json:"compose"`
	Tables    map[string]string `json:"tables"`
	Templates []json.RawMessage `json:"templates"`
}

// TemplateHead is what every IR template states: its family, the op's name and multiplicity per
// step, and whether it reads the batch's contexts (then FULL mode prices it too).
type TemplateHead struct {
	Family string  `json:"family"`
	Name   string  `json:"name"`
	Rep    float64 `json:"rep"`
	Ctx    bool    `json:"ctx"`
}

// Op is one closed-form op of a step: its (G, H) seconds at the step's geometry, times its
// multiplicity. An op owns its scratch, so a Model's ops are cloned per pricer.
type Op interface {
	price(e *coefs, g *geo, reqs []engine.Scheduled) (G, H float64)
	clone() Op
}

// families build an Op from its IR template; each family's file registers itself.
var families = map[string]func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error){}

func floats(s string) ([]float64, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(b)%8 != 0 {
		return nil, fmt.Errorf("table of %d bytes is not float64s", len(b))
	}
	out := make([]float64, len(b)/8)
	for i := range out {
		out[i] = math.Float64frombits(binary.LittleEndian.Uint64(b[8*i:]))
	}
	return out, nil
}

// coefsFrom builds the evaluator's coefficients from exp(theta) by launch.NAMES name and the chip.
func coefsFrom(c, chip map[string]float64) (coefs, error) {
	need := []string{"eps_bf16", "eps_fp8", "eps_tf32", "eps_cc", "sfu_rate", "eta_hbm", "bw_sm", "l2bw", "lat", "c_cta",
		"t_launch", "t_host", "link_bw", "link_alpha", "nvls_bw", "net_bw", "net_alpha", "pcie_bw", "pcie_alpha",
		"comm_bw_sm", "eps_mma2", "t_pyop", "t_chain", "p"}
	for _, k := range need {
		if _, ok := c[k]; !ok {
			return coefs{}, fmt.Errorf("coef %s missing", k)
		}
	}
	for _, k := range []string{"sms", "bf16", "fp8", "tf32", "fp32", "hbm"} {
		if chip[k] <= 0 {
			return coefs{}, fmt.Errorf("chip %s missing", k)
		}
	}
	return coefs{epsBF16: c["eps_bf16"], epsFP8: c["eps_fp8"], epsTF32: c["eps_tf32"], epsCC: c["eps_cc"],
		sfuRate: c["sfu_rate"], etaHBM: c["eta_hbm"], bwSM: c["bw_sm"], l2bw: c["l2bw"], lat: c["lat"],
		cCTA: c["c_cta"], tLaunch: c["t_launch"], tHost: c["t_host"], linkBW: c["link_bw"],
		linkAlpha: c["link_alpha"], nvlsBW: c["nvls_bw"], netBW: c["net_bw"], netAlpha: c["net_alpha"],
		pcieBW: c["pcie_bw"], pcieAlpha: c["pcie_alpha"], commBWSM: c["comm_bw_sm"], epsMMA2: c["eps_mma2"],
		tPyop: c["t_pyop"], tChain: c["t_chain"], p: c["p"],
		sms: chip["sms"], bf16: chip["bf16"], fp8: chip["fp8"], tf32: chip["tf32"], fp32: chip["fp32"], hbm: chip["hbm"]}, nil
}

// readIR returns the step IR's bytes: path, or path+".gz" decompressed when path does not exist (a
// repository IR of 160000 bytes or more is committed gzipped, SUB-13). The digest is of these bytes.
func readIR(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return raw, err
	}
	z, zerr := os.ReadFile(path + ".gz")
	if zerr != nil {
		return nil, err
	}
	r, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, fmt.Errorf("%s.gz: %w", path, err)
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

// Load reads a step IR file.
func Load(path string) (*Model, error) {
	raw, err := readIR(path)
	if err != nil {
		return nil, fmt.Errorf("expstep: %w", err)
	}
	sum := sha256.Sum256(raw)
	var f irFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("expstep: %s: %w", path, err)
	}
	if f.Kind != "blis-exp-step-ir" || f.Version != Version {
		return nil, fmt.Errorf("expstep: %s: kind %q version %d, this build reads blis-exp-step-ir version %d", path, f.Kind, f.Version, Version)
	}
	if f.Generator.Evaluator != EvaluatorDigest {
		return nil, fmt.Errorf("expstep: %s was priced with launch.py evaluator %.16s; this build implements %.16s (port breadth/launch.py to waves.go, then bump EvaluatorDigest)",
			path, f.Generator.Evaluator, EvaluatorDigest)
	}
	m := &Model{path: path, sha: hex.EncodeToString(sum[:]), init: f.Init,
		q: f.Cfg.Q, mnbt: f.Cfg.MNBT, mns: f.Cfg.MNS, maxCap: f.Cfg.MaxCapture, decMax: f.Cfg.DecMaxReqs,
		chain: f.Compose.Chain, update: f.Compose.Update, tPy: f.Compose.TPyop}
	if f.Compose.TDrv == nil {
		return nil, fmt.Errorf("expstep: %s: compose has no t_drv", path)
	}
	m.tDrv = *f.Compose.TDrv
	for i, k := range []string{"FULL", "PIECEWISE", "EAGER"} {
		v, ok := f.Compose.Replays[k]
		if !ok {
			return nil, fmt.Errorf("expstep: %s: compose.replays has no %s", path, k)
		}
		m.replays[i] = v
		p, ok := f.Compose.PyOps[k]
		if !ok {
			return nil, fmt.Errorf("expstep: %s: compose.pyops has no %s", path, k)
		}
		m.pyops[i] = p
	}
	for name, dst := range map[string]*[]float64{"full_G": &m.fullG, "full_H": &m.fullH, "T_G": &m.tG, "T_H": &m.tH,
		"Bpw_G": &m.bpwG, "Bpw_H": &m.bpwH, "Beg_G": &m.begG, "Beg_H": &m.begH} {
		s, ok := f.Tables[name]
		if !ok {
			return nil, fmt.Errorf("expstep: %s: no table %s", path, name)
		}
		if *dst, err = floats(s); err != nil {
			return nil, fmt.Errorf("expstep: %s: table %s: %w", path, name, err)
		}
	}
	if len(m.tG) != m.mnbt+1 || len(m.fullG) != m.decMax+1 || len(m.bpwG) != m.mns+1 || len(m.begG) != m.mns+1 {
		return nil, fmt.Errorf("expstep: %s: table lengths do not match cfg", path)
	}
	if m.e, err = coefsFrom(f.Coef, f.Chip); err != nil {
		return nil, fmt.Errorf("expstep: %s: %w", path, err)
	}
	m.decSizes, m.tokSizes = f.Cfg.DecSizes, f.Cfg.TokSizes
	for _, t := range f.Templates {
		var h TemplateHead
		if err := json.Unmarshal(t, &h); err != nil {
			return nil, fmt.Errorf("expstep: %s: template: %w", path, err)
		}
		var ctx struct {
			Ctx *bool `json:"ctx"`
		}
		if err := json.Unmarshal(t, &ctx); err != nil || ctx.Ctx == nil {
			return nil, fmt.Errorf("expstep: %s: template %s states no ctx", path, h.Name)
		}
		build, ok := families[h.Family]
		if !ok {
			return nil, fmt.Errorf("expstep: %s: template %s: family %q not implemented", path, h.Name, h.Family)
		}
		op, err := build(t, h, m)
		if err != nil {
			return nil, fmt.Errorf("expstep: %s: %s (%s): %w", path, h.Name, h.Family, err)
		}
		m.ops = append(m.ops, op)
		m.inFull = append(m.inFull, h.Ctx)
	}
	return m, nil
}

// CheckInit refuses an IR lowered for another deployment: init is the document BLIS states for
// the deployment it prices ({"model", "tp", "version", "settings"}), compared after a JSON round
// trip with the one the IR was lowered from. settings.host_cpu and settings.host_key name the host
// a reproduced run ran on; they are generator inputs the IR records and are not compared.
func (m *Model) CheckInit(init any) error {
	b, err := json.Marshal(init)
	if err != nil {
		return err
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		return err
	}
	if !reflect.DeepEqual(stripHost(got), stripHost(m.init)) {
		want, _ := json.Marshal(m.init)
		return fmt.Errorf("expstep: %s was lowered for init %s, the deployment states %s", m.path, want, b)
	}
	return nil
}

func stripHost(init map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range init {
		out[k] = v
	}
	if s, ok := init["settings"].(map[string]any); ok {
		c := map[string]any{}
		for k, v := range s {
			if k != "host_cpu" && k != "host_key" {
				c[k] = v
			}
		}
		out["settings"] = c
	}
	return out
}

// Clone is a model that shares m's read-only tables and has its own scratch and memo: one per
// pricer (an engine instance prices one step at a time).
func (m *Model) Clone() *Model {
	c := *m
	c.ops = make([]Op, len(m.ops))
	for i, o := range m.ops {
		c.ops[i] = o.clone()
	}
	c.last = nil
	c.lastT = 0
	return &c
}

// geo is the recipe geometry (recipes/vllm-0.35.0.py geometry) of one batch.
type geo struct {
	mode          int
	B, T          int
	Bd, Td        int
	qd, ctxd      int
	Bp, Pp        int
	sqp, skp      int
	skpMax, pfx   int
	Tg            int
	graph, agraph bool
}

func roundEven(num, den int) int { return int(math.RoundToEven(float64(num) / float64(den))) }

func pad(x int, sizes []int) int {
	for _, s := range sizes {
		if s >= x {
			return s
		}
	}
	return x
}

func (m *Model) geometry(reqs []engine.Scheduled) geo {
	var g geo
	q := m.q
	uniform := true
	Sd, Sp, Cp := 0, 0, 0
	for i := range reqs {
		n, c := reqs[i].Tokens, reqs[i].Computed
		g.B++
		g.T += n
		if n <= q && c > 0 {
			g.Bd++
			g.Td += n
			Sd += c + n
			if n != q {
				uniform = false
			}
		} else {
			g.Bp++
			g.Pp += n
			Sp += c + n
			Cp += c
			g.skpMax = max(g.skpMax, c+n)
			uniform = false
		}
	}
	if g.Bd > 0 {
		g.qd = roundEven(g.Td, g.Bd)
		g.ctxd = roundEven(Sd, g.Bd)
	}
	if g.Bp > 0 {
		g.sqp = roundEven(g.Pp, g.Bp)
		g.skp = roundEven(Sp, g.Bp)
		g.pfx = roundEven(Cp, g.Bp)
	}
	switch {
	case uniform && g.B <= m.decMax:
		g.mode = modeFull
		g.Tg = pad(g.B, m.decSizes) * q
	case g.T <= m.maxCap:
		g.mode = modePiecewise
		g.Tg = pad(g.T, m.tokSizes)
	default:
		g.mode = modeEager
		g.Tg = g.T
	}
	g.graph = g.mode != modeEager
	g.agraph = g.mode == modeFull
	return g
}

// Seconds prices one batch.
func (m *Model) Seconds(reqs []engine.Scheduled) float64 {
	if len(reqs) == len(m.last) && len(reqs) > 0 {
		same := true
		for i := range reqs {
			if reqs[i].Tokens != m.last[i][0] || reqs[i].Computed != m.last[i][1] {
				same = false
				break
			}
		}
		if same {
			return m.lastT
		}
	}
	t := m.price(reqs)
	m.last = m.last[:0]
	for i := range reqs {
		m.last = append(m.last, [2]int{reqs[i].Tokens, reqs[i].Computed})
	}
	m.lastT = t
	return t
}

func (m *Model) price(reqs []engine.Scheduled) float64 {
	if len(reqs) == 0 {
		return 0
	}
	m.g = m.geometry(reqs)
	g := &m.g
	if g.T > m.mnbt || g.B > m.mns {
		panic(fmt.Errorf("expstep: %s: batch of %d requests and %d tokens is outside the IR (max_num_seqs %d, max_num_batched_tokens %d)",
			m.path, g.B, g.T, m.mns, m.mnbt))
	}
	var G, H float64
	switch g.mode {
	case modeFull:
		G, H = m.fullG[g.B], m.fullH[g.B]
	case modePiecewise:
		G, H = m.tG[g.T]+m.bpwG[g.B], m.tH[g.T]+m.bpwH[g.B]
	default:
		G, H = m.tG[g.T]+m.begG[g.B], m.tH[g.T]+m.begH[g.B]
	}
	if m.trace != nil {
		m.trace(0, G)
		m.trace(1, H)
	}
	full := g.mode == modeFull
	for i, o := range m.ops {
		if full && !m.inFull[i] {
			continue
		}
		pg, ph := o.price(&m.e, g, reqs)
		G += pg
		H += ph
		if m.trace != nil {
			m.trace(0, pg)
			m.trace(1, ph)
		}
	}
	H += m.replays[g.mode] * m.tDrv
	H += m.pyops[g.mode] * m.tPy
	if m.trace != nil {
		m.trace(1, m.replays[g.mode]*m.tDrv)
		m.trace(1, m.pyops[g.mode]*m.tPy)
	}
	fB := float64(g.B)
	chain := 0.0
	for i, c := range m.chain {
		if i == 0 {
			chain = (c[0] + c[1]*fB) * m.tPy
		} else {
			chain += (c[0] + c[1]*fB) * m.tPy
		}
	}
	upd := (m.update[0] + m.update[1]*fB) * m.tPy
	if m.trace != nil {
		m.trace(1, chain)
		m.trace(2, upd)
	}
	t := math.Max(math.Max(G, H+chain), upd)
	if math.IsNaN(t) || t <= 0 || math.IsInf(t, 0) {
		panic(fmt.Errorf("expstep: %s: step price %v for %d requests, %d tokens (an IR table entry the lowering did not reach)", m.path, t, g.B, g.T))
	}
	return t
}

// Duration is the step's duration in microseconds, at least one, as the pipe hook rounded it.
func (m *Model) Duration(b engine.Batch) engine.Duration {
	return max(engine.Duration(math.Round(m.Seconds(b.Reqs)*1e6)), 1)
}
