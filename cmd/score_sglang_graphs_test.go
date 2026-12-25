package cmd

import (
	"fmt"
	"maps"
	"testing"
)

// The graph settings of an older SGLang launch reach the port under the names later releases gave them.
func TestScore_SGLangGraphFlagsFollowTheRunsRelease(t *testing.T) {
	const field = "cuda_graph_backend_prefill"
	get := func(fs []runFact, key string) any {
		for _, f := range fs {
			if f.Key == key {
				return f.Value
			}
		}
		return nil
	}
	for _, c := range []struct {
		name, version, model string
		facts                []runFact
		want                 any
	}{
		{"deprecated alias", "0.5.12", "deepseek-r1-0528", []runFact{{Key: "disable_piecewise_cuda_graph", Value: true}}, "disabled"},
		{"alias not set", "0.5.12", "deepseek-r1-0528", []runFact{{Key: "disable_piecewise_cuda_graph", Value: false}}, nil},
		{"multimodal model before v0.5.16", "0.5.14", "qwen3.5-397b-a17b-fp8", nil, "disabled"},
		{"multimodal model from v0.5.16", "0.5.19", "qwen3.5-397b-a17b-fp8", nil, nil},
		{"latent attention keeps the graph", "0.5.12", "deepseek-r1-0528", nil, nil},
		{"text model", "0.5.14", "glm-5", nil, nil},
		{"text model on the release's list without the graph", "0.5.12", "glm-5-nvfp4", nil, "disabled"},
		{"a later model of the family", "0.5.12", "glm-5.3-flash", nil, nil},
		{"stated by the run", "0.5.14", "qwen3.5-397b-a17b", []runFact{{Key: field, Value: "tc_piecewise"}}, "tc_piecewise"},
	} {
		cell := &scoreCell{Version: c.version, Model: c.model}
		if got := get(cell.sglangPrefillGraphDisabled(c.facts, "run"), field); got != c.want {
			t.Errorf("%s: %s = %v, want %v", c.name, field, got, c.want)
		}
	}
	r1 := &scoreCell{Version: "0.5.12", Model: "deepseek-r1-0528"}
	if got := get(r1.sglangPrefillGraphDisabled(nil, "run"), "cuda_graph_max_bs_prefill"); got != sglangMLAPrefillGraph {
		t.Errorf("latent attention captures prefills to %v tokens, want %d", got, sglangMLAPrefillGraph)
	}
	stated := []runFact{{Key: "cuda_graph_max_bs_prefill", Value: 512}}
	if got := r1.sglangPrefillGraphDisabled(stated, "run"); len(got) != 1 {
		t.Errorf("a stated size is overridden: %v", got)
	}
	fs := sglangDecodeGraphs([]runFact{{Key: "cuda_graph_max_bs", Value: 32}, {Key: "tp_size", Value: 4}})
	if get(fs, "cuda_graph_max_bs_decode") != 32 || get(fs, "cuda_graph_max_bs") != nil || get(fs, "tp_size") != 4 {
		t.Errorf("--cuda-graph-max-bs became %v, want the decode graphs' largest batch", fs)
	}
}

// A server's log of its arguments and the launch command that produced it describe one server, whatever the number of ranks.
func TestScore_SGLangLogAndLaunchDescribeOneServer(t *testing.T) {
	values := func(dp int, source string, argv ...string) map[string]any {
		fs, err := (&scoreCell{Version: "0.5.14", Model: "deepseek-v4-pro", DP: dp, ServerArgs: &cellServerArgs{Argv: argv, Source: source}}).sglangServerFacts()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]any{}
		for _, f := range fs {
			out[f.Key] = fmt.Sprint(f.Value)
		}
		return out
	}
	const log, command = "InferenceX logged server_args", "job log, command= line"
	for _, c := range []struct {
		name           string
		dp             int
		logged, launch []string
	}{
		{"eight ranks", 8, []string{"--enable-dp-attention", "--chunked-prefill-size=2048", "--schedule-conservativeness=0.3"},
			[]string{"--enable-dp-attention", "--chunked-prefill-size=16384", "--schedule-conservativeness=1"}},
		{"four ranks, own conservativeness", 4, []string{"--enable-dp-attention", "--chunked-prefill-size=8192", "--schedule-conservativeness=0.999"},
			[]string{"--enable-dp-attention", "--chunked-prefill-size=32768", "--schedule-conservativeness=3.33"}},
		{"chunking off", 8, []string{"--enable-dp-attention", "--chunked-prefill-size=-1"}, []string{"--enable-dp-attention", "--chunked-prefill-size=-1"}},
		{"one rank", 1, []string{"--chunked-prefill-size=8192", "--schedule-conservativeness=0.3"}, []string{"--chunked-prefill-size=8192", "--schedule-conservativeness=0.3"}},
		{"replicas without attention data parallelism", 2, []string{"--chunked-prefill-size=8192"}, []string{"--chunked-prefill-size=8192"}},
	} {
		if got, want := values(c.dp, log, c.logged...), values(c.dp, command, c.launch...); !maps.Equal(got, want) {
			t.Errorf("%s: the log gives %v, the launch command %v", c.name, got, want)
		}
	}
}
