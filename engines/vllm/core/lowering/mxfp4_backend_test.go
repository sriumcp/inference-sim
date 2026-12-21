package lowering

import "testing"

// The selection law against the pin's lines (oracle/mxfp4.py, humming/priority.py @3b3ffc97).
func TestSelectMXFP4BackendFollowsThePin(t *testing.T) {
	for _, c := range []struct {
		name   string
		v4     bool
		major  int
		stated string
		want   string
	}{
		{"v4 auto sm90: Humming ahead of Marlin (priority.py:9,23; mxfp4.py:501-526)", true, 9, "auto", "humming"},
		{"v4 unstated sm90", true, 9, "", "humming"},
		{"gpt-oss auto sm90: TRITON precedes Marlin and Humming (mxfp4.py:460-498)", false, 9, "auto", "triton"},
		{"v4 explicit marlin (map_mxfp4_backend :432)", true, 9, "marlin", "marlin"},
		{"gpt-oss explicit marlin", false, 9, "Marlin", "marlin"},
		{"v4 explicit humming", true, 9, "humming", "humming"},
		{"explicit wins on any part", true, 10, "marlin", "marlin"},
		{"auto off sm90 is another rule's", true, 10, "auto", ""},
		{"auto on sm89", false, 8, "auto", ""},
		{"a value the mapping lacks is not resolved here", true, 9, "deep_gemm_mega_moe", ""},
	} {
		if got := selectMXFP4Backend(c.v4, c.major, c.stated); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
