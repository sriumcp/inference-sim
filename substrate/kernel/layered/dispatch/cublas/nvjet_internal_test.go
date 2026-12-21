package cublas

import (
	"compress/gzip"
	"encoding/json"
	"math/rand"
	"os"
	"regexp"
	"sort"
	"strconv"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const candidateSet = "../../../../registry/kernelfacts/candidates/cublas-13.4.0.1-nvjet.json.gz"

// GIVEN the pinned cuBLAS's nvjet candidate set (names recorded by public profilers)
// WHEN its sm_90 bf16 TNT configurations with a token tile of 8 to 64 and a weight tile at least
// as wide are listed
// THEN they are exactly the rule's tiles, with the stages the names state, in the rule's order:
// the rule offers no configuration the library lacks and omits none it has.
func TestNvjetTilesAreInTheCandidateSet(t *testing.T) {
	f, err := os.Open(candidateSet)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version string
		Names   []struct{ Name string }
	}
	if err := json.NewDecoder(z).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "13.4.0.1" {
		t.Fatalf("candidate set version %q", doc.Version)
	}
	rx := regexp.MustCompile(`^nvjet_sm90_tst_(\d+)x(\d+)_64x(\d+)_\d+x\d+[a-z0-9_]*?_[hv]_[A-Za-z0-9_]*?_?TNT$`)
	seen := map[nvjetTile]bool{}
	for _, n := range doc.Names {
		m := rx.FindStringSubmatch(n.Name)
		if m == nil {
			continue
		}
		var v [3]uint16
		for i := range v {
			x, _ := strconv.Atoi(m[i+1])
			v[i] = uint16(x)
		}
		if v[1] <= SmallM && v[0] >= v[1] {
			seen[nvjetTile{W: v[0], T: v[1], Stages: v[2]}] = true
		}
	}
	var want []nvjetTile
	for c := range seen {
		want = append(want, c)
	}
	sort.Slice(want, func(i, j int) bool {
		if want[i].T != want[j].T {
			return want[i].T < want[j].T
		}
		return want[i].W < want[j].W
	})
	if len(want) != len(nvjetTiles) {
		t.Fatalf("candidate set has %d small-M configurations, the rule %d: %v", len(want), len(nvjetTiles), want)
	}
	for i := range want {
		if want[i] != nvjetTiles[i] {
			t.Errorf("configuration %d: candidate set %+v, rule %+v", i, want[i], nvjetTiles[i])
		}
	}
}

// GIVEN random GEMMs at M 1..SmallM on chips of 78, 114 and 132 SMs
// WHEN the small-M rule chooses
// THEN its laws hold: the token tile is M rounded up to 8; the weight tile is the smallest of that
// token tile's whose tiles fit on the SMs, or the largest (persistent) when none does; the grid
// rounds the tiles up to whole clusters of the largest power of two up to 4 that the tiles fill;
// the split is the largest that keeps more than 20 k-blocks per split and fits the SMs (1 when the
// tiles alone fill them); the motif's grid never exceeds the SMs when no tile fits, and the
// instance can run K.
func TestNvjetSmallMLaws(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for it := 0; it < 20000; it++ {
		m := 1 + r.Int63n(SmallM)
		n := 1 + r.Int63n(1<<int(1+r.Intn(18)))
		k := 1 + r.Int63n(1<<int(1+r.Intn(16)))
		sms := []int64{78, 114, 132}[r.Intn(3)]
		inst := nvjetSmallM(m, n, k, sms)
		tt, w := int64(inst.Tile[0]), int64(inst.Tile[1])
		if tt < m || tt-m >= 8 || tt%8 != 0 { // M rounded up to a multiple of 8, the recorded token tiles
			t.Fatalf("M %d: token tile %d", m, tt)
		}
		var ws []int64
		for _, c := range nvjetTiles {
			if int64(c.T) == tt {
				ws = append(ws, int64(c.W))
			}
		}
		fits := func(w int64) bool { return motifs.Cdiv(n, w) <= sms }
		persistent := inst.Algo&gemm.AlgoPersistentGrid != 0
		if persistent != !fits(w) || (persistent && w != ws[len(ws)-1]) {
			t.Fatalf("N %d on %d SMs: weight tile %d, persistent %v", n, sms, w, persistent)
		}
		for _, x := range ws {
			if x < w && fits(x) {
				t.Fatalf("N %d on %d SMs: weight tile %d, but %d fits", n, sms, w, x)
			}
		}
		wt := motifs.Cdiv(n, w)
		cl := int64(1) << ((inst.Algo >> 1) & 7)
		if cl > maxCluster || cl > wt || (cl*2 <= min(wt, maxCluster)) {
			t.Fatalf("%d weight tiles: cluster %d", wt, cl)
		}
		grid := motifs.Cdiv(wt, cl) * cl
		kb := motifs.Cdiv(k, gemm.BK)
		s := int64(inst.Split)
		ok := func(s int64) bool { return s == 1 || (kb/s >= minSplitKBlocks && grid*s <= sms) }
		if s < 1 || !ok(s) || (grid < sms && ok(s+1)) || (grid >= sms && s != 1) {
			t.Fatalf("M %d N %d K %d on %d SMs: split %d over grid %d", m, n, k, sms, s, grid)
		}
		if !gemm.Valid(inst, k) {
			t.Fatalf("M %d N %d K %d: split %d cannot run K", m, n, k, s)
		}
	}
}
