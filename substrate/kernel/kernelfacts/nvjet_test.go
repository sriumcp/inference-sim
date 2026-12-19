package kernelfacts

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"testing"
)

const nvjetCandidates = "candidates/cublas-13.4.0.1-nvjet.json.gz"

type candidateDoc struct {
	Kind    string `json:"kind"`
	Library string `json:"library"`
	Version string `json:"version"`
	Family  string `json:"family"`
	Note    string `json:"note"`
	Sources []struct {
		URL       string `json:"url"`
		SHA256    string `json:"sha256"`
		Commit    string `json:"commit"`
		Delta     string `json:"delta"`
		Artifacts []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"artifacts"`
	} `json:"sources"`
	Names []struct {
		Name string   `json:"name"`
		Seen []string `json:"seen"`
	} `json:"names"`
}

func loadCandidates(t *testing.T) candidateDoc {
	t.Helper()
	raw, err := ReadData(filepath.Join(dataDir, nvjetCandidates))
	if err != nil {
		t.Fatal(err)
	}
	var d candidateDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// The candidate set of cuBLAS's runtime-generated nvjet kernels is read by one grammar (the
// format string libcublasLt.so.13 holds), and what the grammar reads is physically possible:
// every name parses; its arch is one the records were taken on; the tile is a whole number of
// MMA fragments; the pipeline has at least two stages; and the shared memory its main loop needs
// by the estimation rule fits the arch's per-block limit. A wrong operand width, a 2-CTA tile not
// split across its pair, or a misread field breaks the last law on the recorded names.
func TestEveryNvjetCandidateParsesAndFitsTheArch(t *testing.T) {
	d := loadCandidates(t)
	if d.Kind != "KernelCandidates" || d.Library != "cublas" || d.Family != "nvjet" || len(d.Names) < 1000 {
		t.Fatalf("candidate file %s: kind %q library %q family %q, %d names", nvjetCandidates, d.Kind, d.Library, d.Family, len(d.Names))
	}
	if !sort.SliceIsSorted(d.Names, func(i, j int) bool { return d.Names[i].Name < d.Names[j].Name }) {
		t.Error("candidate names are not sorted")
	}
	for _, s := range d.Sources {
		if s.Commit == "" || s.Delta == "" || s.URL == "" {
			t.Errorf("source %+v lacks its commit, delta or URL", s)
		}
	}
	perArch := map[int]int{}
	for i, c := range d.Names {
		if i > 0 && d.Names[i-1].Name == c.Name {
			t.Errorf("%s twice", c.Name)
		}
		if len(c.Seen) == 0 {
			t.Errorf("%s has no source", c.Name)
		}
		n, err := ParseNvjet(c.Name)
		if err != nil {
			t.Error(err)
			continue
		}
		lim, ok := smemPerBlock[fmt.Sprintf("sm_%d", n.SM)]
		switch {
		case !ok:
			t.Errorf("%s: arch sm_%d is not one the records cover", c.Name, n.SM)
		case n.TileM%8 != 0 || n.TileN%8 != 0 || n.TileK%16 != 0:
			t.Errorf("%s: tile %dx%dx%d is not whole MMA fragments", c.Name, n.TileM, n.TileN, n.TileK)
		case n.Stages < 2:
			t.Errorf("%s: %d stages", c.Name, n.Stages)
		case uint64(n.EstimatedSmem()) > lim:
			t.Errorf("%s: main loop needs %d bytes of shared memory, over sm_%d's %d", c.Name, n.EstimatedSmem(), n.SM, lim)
		}
		perArch[n.SM]++
	}
	if perArch[90] == 0 || perArch[100] == 0 {
		t.Errorf("candidates per arch %v: want both sm_90 and sm_100", perArch)
	}
}

func TestParseNvjetReadsEveryField(t *testing.T) {
	n, err := ParseNvjet("nvjet_sm100_qqtst_64x208_128x10_2x2_2cta_h_bz_coopA_splitK_TNT")
	if err != nil {
		t.Fatal(err)
	}
	want := Nvjet{SM: 100, Types: "qqtst", TileM: 64, TileN: 208, TileK: 128, Stages: 10, ClusterM: 2, ClusterN: 2,
		ClusterSuffix: "_2cta", Raster: 'h', Flags: []string{"bz", "coopA", "splitK"}, Layout: "TNT"}
	if fmt.Sprint(n) != fmt.Sprint(want) {
		t.Errorf("got %+v, want %+v", n, want)
	}
	if got := n.EstimatedSmem(); got != 10*(64+208)*128*1/2 {
		t.Errorf("EstimatedSmem = %d", got)
	}
	for _, bad := range []string{"nvjet_sm90_tst_64x56_64x14_2x4_h_bz", "nvjet_sm90_zzz_64x56_64x14_2x4_h_bz_TNT", "sm90_xmma_gemm"} {
		if _, err := ParseNvjet(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func FuzzParseNvjet(f *testing.F) {
	f.Add("nvjet_sm90_tst_64x56_64x14_2x4_h_bz_TNT")
	f.Add("nvjet_sm100_oohsh_128x128_256x7_2x1_2cta_v_bx_Avec16UE4M3_Bvec16UE4M3_TNT")
	f.Fuzz(func(t *testing.T, s string) {
		n, err := ParseNvjet(s)
		if err == nil && (n.Types == "" || len(n.Layout) != 3) {
			t.Fatalf("%q parsed to %+v", s, n)
		}
		if err == nil {
			_ = n.EstimatedSmem()
		}
	})
}
