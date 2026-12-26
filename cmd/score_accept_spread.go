package cmd

import "strings"

// acceptSpreads are how much acceptance differs between requests, by model: the coefficient of variation of the
// verifies an output token takes. Each is read from the accept lengths that servers of the model logged while they
// ran at most 8 requests at once (substrate/registry/experiments/invariance/e2e/accept_spread). DeepSeek-R1's logs fail
// the check there, so its value is the one that its records' own percentiles of the time per token imply.
var acceptSpreads = []struct {
	model  string // a prefix of the cell's model
	spread float64
}{
	{"deepseek-r1-0528", 0.07},
	{"deepseek-v4-pro", 0.179},
	{"glm-5", 0.104},
	{"minimax-m3", 0.236},
	{"qwen3.5-397b-a17b", 0.087},
}

// acceptSpread is how much acceptance differs between the cell's requests: the cell's own statement, else its
// model's, else 0 (every request accepts alike) for a model with no server log.
func (c *scoreCell) acceptSpread() float64 {
	if c.AcceptSpread != nil {
		return *c.AcceptSpread
	}
	for _, s := range acceptSpreads {
		if strings.HasPrefix(c.Model, s.model) {
			return s.spread
		}
	}
	return 0
}
