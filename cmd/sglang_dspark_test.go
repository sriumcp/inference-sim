package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sglangDSparkScenario = "minimax-m3.1-flash-b300-sglang-dspark.yaml"

// dsparkRun is what the DSpark tests read of a run's Result.
type dsparkRun struct{ tpot, weights, kvPerToken, blocks float64 }

// runDSpark runs the MiniMax-M3.1-Flash DSpark scenario after the given line edits ("" removes a line).
func runDSpark(t *testing.T, edits map[string]string, args ...string) (dsparkRun, string, error) {
	t.Helper()
	return runDSparkOn(t, "b300", edits, args...)
}

// runDSparkOn is runDSpark on another part.
func runDSparkOn(t *testing.T, hardware string, edits map[string]string, args ...string) (dsparkRun, string, error) {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "testdata", "kernel", "sglang", sglangDSparkScenario))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(src), "hardware: b300", "hardware: "+hardware, 1)
	for from, to := range edits {
		if !strings.Contains(body, "      "+from+"\n") {
			t.Fatalf("the scenario has no line %q", from)
		}
		if to != "" {
			to = "      " + strings.ReplaceAll(to, "\n", "\n      ") + "\n"
		}
		body = strings.Replace(body, "      "+from+"\n", to, 1)
	}
	return runBlockDrafter(t, body, args...)
}

// runBlockDrafter runs a scenario whose pool may draft in blocks.
func runBlockDrafter(t *testing.T, body string, args ...string) (dsparkRun, string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runKernelCLI(t, append([]string{"run", "--scenarios", dir, "--scenario", "s.yaml",
		"--rate", "4", "--num-requests", "8", "--seed", "1"}, args...)...)
	if err != nil {
		return dsparkRun{}, string(stderr), err
	}
	var doc struct {
		Metrics map[string]struct{ Value float64 }
		Reports struct {
			Kernel map[string]struct {
				Memory struct {
					KVBlocks        float64 `json:"kv_blocks"`
					KVBytesPerBlock float64 `json:"kv_bytes_per_block"`
					BlockSize       float64 `json:"block_size_tokens"`
					PerGPU          struct {
						Weights float64 `json:"weights_bytes"`
					} `json:"per_gpu"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	m := doc.Reports.Kernel["colocated"].Memory
	return dsparkRun{tpot: doc.Metrics["tpot_mean_ms"].Value, weights: m.PerGPU.Weights,
		kvPerToken: m.KVBytesPerBlock / m.BlockSize, blocks: m.KVBlocks}, "", nil
}

var withoutDSpark = map[string]string{"speculative_algorithm: DSPARK": "", "speculative_dspark_block_size: 7": ""}

func acceptedPerStep(length string) []string {
	return []string{"--speculative-acceptance-length", length}
}

// GIVEN MiniMax-M3.1-Flash with and without its DSpark drafter
// WHEN each accepted step advances one token, and when it advances four
// THEN drafting costs time where nothing is accepted and saves it where the drafts are, and the drafter's weights and
// its KV rows, one for every token of the pool although its attention reads a window, are held beside the target's.
func TestSGLangDSparkCostsItsDrafterAndPaysInAcceptedTokens(t *testing.T) {
	plain, msg, err := runDSpark(t, withoutDSpark)
	if err != nil {
		t.Fatal(err, msg)
	}
	none, msg, err := runDSpark(t, nil, acceptedPerStep("1.0")...)
	if err != nil {
		t.Fatal(err, msg)
	}
	four, msg, err := runDSpark(t, nil, acceptedPerStep("4.0")...)
	if err != nil {
		t.Fatal(err, msg)
	}
	if !(none.tpot > plain.tpot) || !(four.tpot < plain.tpot) {
		t.Errorf("mean TPOT %.3f ms without a drafter, %.3f ms with nothing accepted, %.3f ms at 4 tokens a step; want the drafter to cost, then pay",
			plain.tpot, none.tpot, four.tpot)
	}
	if !(none.weights > plain.weights) {
		t.Errorf("weights per GPU: %.0f with the drafter, %.0f without", none.weights, plain.weights)
	}
	// Five layers of 4 KV heads of 128 on four ranks, in bfloat16: 5 x 1 x (128 + 128) x 2 bytes a token
	// (dflash_draft_cell_size_per_token, speculative/dflash_utils.py:122-158@c4af57ff).
	if got := none.kvPerToken - plain.kvPerToken; got != 2560 {
		t.Errorf("the drafter adds %.0f KV bytes a token, want 2560", got)
	}
}

// GIVEN the drafter's KV stored in fp8 beside a bfloat16 target
// THEN its bytes a token halve and the pool holds more of them; the target's own bytes do not move.
func TestSGLangDSparkDraftKVDtypeSizesTheDraftersRowsAlone(t *testing.T) {
	bf16, msg, err := runDSpark(t, nil, acceptedPerStep("4.0")...)
	if err != nil {
		t.Fatal(err, msg)
	}
	fp8, msg, err := runDSpark(t, map[string]string{"speculative_dspark_block_size: 7": "speculative_dspark_block_size: 7\nspeculative_draft_kv_cache_dtype: fp8_e4m3"},
		acceptedPerStep("4.0")...)
	if err != nil {
		t.Fatal(err, msg)
	}
	if got := bf16.kvPerToken - fp8.kvPerToken; got != 1280 {
		t.Errorf("fp8 draft KV saves %.0f bytes a token, want half of the drafter's 2560", got)
	}
	if !(fp8.blocks > bf16.blocks) {
		t.Errorf("%.0f pages with fp8 draft KV, %.0f with bfloat16; want more", fp8.blocks, bf16.blocks)
	}
}

// Settings SGLang refuses for DSpark are refused with its reason, and a separate drafter's block size, which the
// target's checkpoint does not state, is asked for by name.
func TestSGLangDSparkRefusals(t *testing.T) {
	block := "speculative_dspark_block_size: 7"
	for name, c := range map[string]struct{ to, want string }{
		"a verify width other than the block plus one": {block + "\nspeculative_num_draft_tokens: 7", "gamma + 1 (= 8 for gamma=7)"},
		"more than one draft step":                     {block + "\nspeculative_num_steps: 2", "only supports --speculative-num-steps 1"},
		"an empty block":                               {"speculative_dspark_block_size: 0", "to be positive"},
		"no block size":                                {"", "speculative_dspark_block_size"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, msg, err := runDSpark(t, map[string]string{block: c.to}, acceptedPerStep("1.0")...); err == nil || !strings.Contains(msg, c.want) {
				t.Errorf("error %v, stderr %q; want a refusal that says %q", err, msg, c.want)
			}
		})
	}
	if _, msg, err := runDSpark(t, map[string]string{block: block + "\nspeculative_num_draft_tokens: 8\nspeculative_num_steps: 1"}, acceptedPerStep("1.0")...); err != nil {
		t.Errorf("the block size with the verify width it implies is refused: %v %s", err, msg)
	}
}
