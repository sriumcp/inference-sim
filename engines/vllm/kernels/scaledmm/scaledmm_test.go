package scaledmm

import "testing"

// GIVEN the sm90 scaled_mm dispatch (scaled_mm_sm90_fp8_dispatch.cuh:318-349@3b3ffc97)
// WHEN a problem crosses each of its thresholds by one row or column
// THEN the configuration changes exactly there, swap AB is used only up to 64 rows, and the
// 256-row tile only from 8192 rows with depth at least 6144.
func TestSelectThresholds(t *testing.T) {
	cases := []struct {
		m, n, k int64
		want    Config
	}{
		{16, 1280, 4096, M16N1280}, {16, 1281, 4096, M16N8192}, {17, 1280, 4096, M64N1280},
		{64, 1281, 4096, M64N8192}, {65, 1280, 4096, M128}, {128, 99999, 4096, M128},
		{129, 4096, 4096, Default}, {8191, 4096, 8192, Default}, {8192, 4096, 6143, Default},
		{8192, 4096, 6144, M8192K6144},
	}
	for _, c := range cases {
		got := Select(c.m, c.n, c.k)
		if got != c.want {
			t.Errorf("Select(%d, %d, %d) = %s, want %s", c.m, c.n, c.k, got.Name, c.want.Name)
		}
		if got.Swap != (c.m <= 64) {
			t.Errorf("m %d: swap %v", c.m, got.Swap)
		}
	}
}
