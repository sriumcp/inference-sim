package fa4

import "testing"

const sms = 132

// GIVEN FA4's per-call choice on sm90 (_fa4_call; VFA config.py)
// WHEN the call's shape varies
// THEN (a) a native fp8 head size takes the 64-row tile while max_q·G fits 64 rows and the 128-row
// tile beyond; the d 512 dequant path always 64x64; (b) splits never exceed the KV blocks, the SMs
// per block of work, or 128, and a call of at most 4 KV blocks never splits; (c) splits do not grow
// as the requests grow.
func TestChooseLaws(t *testing.T) {
	if c := Choose(1, 2000, 1, 32, 16, 256, 1024, sms); c.TM != 64 || !c.Native || !c.Local {
		t.Errorf("decode d256: %+v", c)
	}
	if c := Choose(33, 1000, 1, 32, 16, 256, 1024, sms); c.TM != 128 || c.TN != 64 {
		t.Errorf("max_q·G 66: %+v", c)
	}
	if c := Choose(4096, 9000, 1, 32, 4, 512, 0, sms); c.TM != 64 || c.TN != 64 || c.Native || c.Local {
		t.Errorf("d512 prefill: %+v", c)
	}
	if c := Choose(1, 256, 1, 32, 4, 512, 0, sms); c.Splits != 1 {
		t.Errorf("4 KV blocks split %d", c.Splits)
	}
	if c := Choose(1, 100000, 1, 1, 1, 256, 1024, sms); c.Splits != (1024+64)/64 {
		t.Errorf("local window: %d splits, want the %d blocks of W + 64 keys", c.Splits, (1024+64)/64)
	}
	prev := int64(1 << 30)
	for b := int64(1); b <= 256; b *= 2 {
		for _, d := range []int64{256, 512} {
			hkv := map[int64]int64{256: 16, 512: 4}[d]
			c := Choose(1, 8000, b, 32, hkv, d, 0, sms)
			nblk := (int64(8000) + c.TN - 1) / c.TN
			if c.Splits > nblk || c.Splits > maxSplits || c.Splits < 1 {
				t.Errorf("b %d d %d: splits %d over %d blocks", b, d, c.Splits, nblk)
			}
			if d == 512 {
				if c.Splits > prev {
					t.Errorf("b %d: splits grew %d -> %d", b, prev, c.Splits)
				}
				prev = c.Splits
			}
		}
	}
}

// GIVEN the same call on compute capability 10 (flash_attn/cute/config.py select_initial_fwd_tile)
// WHEN the drafter of MiniMax-M3.1-Flash verifies few or many query rows over an fp8 cache
// THEN it runs tiles of 128x128 and reads its queries in fp8 at every length, where compute capability 9.0 takes smaller ones.
func TestComputeCapability10TakesOneTile(t *testing.T) {
	for _, q := range []int64{7, 8192} {
		c := choose(q, 4110, 4, 16, 1, 128, 4103, 148, true)
		if c.TM != 128 || c.TN != 128 || !c.Native || !c.Local || c.Splits < 1 || c.Splits > 34 {
			t.Errorf("%d rows: %+v", q, c)
		}
	}
	if c := choose(1, 4110, 4, 16, 1, 128, 4103, 148, false); c.TM == 128 && c.TN == 128 {
		t.Errorf("compute capability 9.0: %+v", c)
	}
}
