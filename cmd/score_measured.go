package cmd

// `blis score`'s measured data. Two forms, each named by --measured:
//
//   - a directory holding vLLM CI perf-eval responses (perf_<org>__<model>.json, as
//     ci.vllm.ai/api/perf returns them: {"rows": [...]}, latencies in seconds);
//   - a JSON file of measured rows in the scorer's own form, {"cells": {"<cell id>": [{"commit",
//     "date", "metrics": {...}, "floor_only"}]}}, for any source (the SGLang static-batch
//     sources' extraction, W5).
//
// Only the cells being scored are read: a perf file is opened only for those cells' models, and
// a row is kept only when its commit and date are the cell's own. A held-out cell is refused
// unless the command states --split heldout with a freeze record (PREREG3 section 8).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/sim/score"
)

// ciLatency are the perf API fields scored in ms (the API holds seconds); the throughput is
// tokens/s per GPU as stored.
var ciFields = []struct {
	key, api string
	scale    float64
}{
	{score.MedianTTFTms, "median_ttft", 1e3}, {score.MedianITLms, "median_itl", 1e3},
	{score.MedianTPOTms, "median_tpot", 1e3}, {score.OutputTputPerGPU, "output_tput_per_gpu", 1},
}

func asFloatAny(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		if x == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// loadVLLMCIRows reads the cells' measured rows from a directory of perf-eval responses.
func loadVLLMCIRows(dir string, cells []*scoreCell) (map[string][]score.Row, error) {
	out := map[string][]score.Row{}
	files := map[string][]map[string]any{}
	for _, c := range cells {
		if score.BaseSource(c.Measured.Source) != score.SourceVLLMCI {
			continue
		}
		hf := c.Measured.HFModel
		rows, ok := files[hf]
		if !ok {
			b, err := os.ReadFile(filepath.Join(dir, "perf_"+strings.ReplaceAll(hf, "/", "__")+".json"))
			if err != nil {
				return nil, fmt.Errorf("cell %s: %w", c.ID, err)
			}
			var doc struct {
				Rows []map[string]any `json:"rows"`
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				return nil, fmt.Errorf("cell %s: %w", c.ID, err)
			}
			rows = doc.Rows
			files[hf] = rows
		}
		type ck struct{ commit, date string }
		want := map[ck]bool{}
		for _, r := range c.Measured.Rows {
			want[ck{short12(fmt.Sprint(r["commit"])), fmt.Sprint(r["date"])}] = true
		}
		for _, d := range c.Measured.RowDates { // round-3 form: one commit, its row dates
			want[ck{short12(c.Measured.VLLMCommit), d}] = true
		}
		for _, r := range rows {
			if r["model"] != hf || r["device"] != strings.ToLower(c.Hardware) {
				continue
			}
			img := fmt.Sprint(r["image"])
			commit := strings.SplitN(img[strings.LastIndex(img, ":")+1:], "-", 2)[0]
			num := func(k string) string { f, _ := asFloatAny(r[k]); return strconv.FormatFloat(f, 'f', -1, 64) }
			if num("tp") != strconv.Itoa(c.TP*c.DP) || num("conc") != strconv.Itoa(c.Concurrency) ||
				num("isl") != strconv.Itoa(c.ISL) || num("osl") != strconv.Itoa(c.OSL) {
				continue
			}
			date := fmt.Sprint(r["date"])
			if !want[ck{short12(commit), date}] {
				continue
			}
			row := score.Row{Commit: commit, Date: date, Metrics: score.Values{}}
			for _, f := range ciFields {
				if v, ok := asFloatAny(r[f.api]); ok {
					x := v * f.scale
					row.Metrics[f.key] = &x
				} else {
					row.Metrics[f.key] = nil
				}
			}
			out[c.ID] = append(out[c.ID], row)
		}
	}
	return out, nil
}

// loadRowsFile reads measured rows in the scorer's own form, for the listed cells only.
func loadRowsFile(path string, cells []*scoreCell) (map[string][]score.Row, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Cells map[string][]score.Row `json:"cells"`
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := map[string][]score.Row{}
	for _, c := range cells {
		if rows, ok := doc.Cells[c.ID]; ok {
			out[c.ID] = rows
		}
	}
	return out, nil
}

// loadMeasured reads every --measured source for the cells; a cell's rows come from one source.
func loadMeasured(paths []string, cells []*scoreCell) (map[string][]score.Row, error) {
	out := map[string][]score.Row{}
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("--measured: %w", err)
		}
		var got map[string][]score.Row
		if fi.IsDir() {
			got, err = loadVLLMCIRows(p, cells)
		} else {
			got, err = loadRowsFile(p, cells)
		}
		if err != nil {
			return nil, fmt.Errorf("--measured %s: %w", p, err)
		}
		for id, rows := range got {
			if _, dup := out[id]; dup {
				return nil, fmt.Errorf("--measured: cell %s has rows in two sources", id)
			}
			out[id] = rows
		}
	}
	return out, nil
}
