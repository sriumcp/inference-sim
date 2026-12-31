package lowering

import "testing"

// GIVEN the kernels that run the projection down on either GPU family, up to a full step's tokens
// WHEN each token count is looked up
// THEN exactly one kernel serves it: the tiers leave no gap and overlap nowhere; on compute capability 10 the split kernels
// stop before the persistent ones start, and a tier's kernel is the cheapest by vLLM's own estimate at both of its ends.
func TestOneKernelServesEveryRowCountOfTheProjectionDown(t *testing.T) {
	const sms, most = 148, 16384
	for _, blackwell := range []bool{false, true} {
		tiles, least := hcDown(blackwell, sms, most), 1
		split := true
		for i, c := range tiles {
			if last := i == len(tiles)-1; c.upTo < least && (!last || !blackwell || c.upTo != 0) {
				t.Fatalf("blackwell %t: tier %d serves %d to %d", blackwell, i, least, c.upTo)
			}
			if c.splits > 1 && !split && blackwell {
				t.Errorf("tier %d splits its depth after a persistent kernel", i)
			}
			split = c.splits > 1 || i == 0
			ends := []int{least, c.upTo}
			if c.upTo == 0 {
				ends[1] = most
			}
			if c.row == rowLamportQK {
				for _, m := range ends {
					var chosen, best float64
					for _, d := range downConfigs {
						cost, ok := d.cost(m, sms)
						if !ok {
							continue
						}
						if best == 0 || cost < best {
							best = cost
						}
						if d.wide == c.wide && d.rows == c.rows && d.splits == c.splits {
							chosen = cost
						}
					}
					if chosen != best {
						t.Errorf("%d rows run a kernel of cost %g, the cheapest is %g", m, chosen, best)
					}
				}
			}
			least = c.upTo + 1
		}
	}
}
