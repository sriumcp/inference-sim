package sched

import "testing"

// orderConnector records, at on_new_request, whether the request is already queued or known.
type orderConnector struct {
	loadingConnector
	s                 *Scheduler
	queued, requested bool
}

func (c *orderConnector) OnNewRequest(r *Request) {
	c.queued = c.s.waiting.len() > 0
	_, c.requested = c.s.requests[r.ID]
}

// add_request calls the connector's on_new_request before it enqueues the request and records it
// in self.requests ("Before enqueueing: may_load_async can use what this records",
// vllm/v1/core/sched/scheduler.py:3384-3388@3b3ffc97).
func TestOnNewRequestRunsBeforeTheRequestIsEnqueued(t *testing.T) {
	s, err := New(Config{MaxNumSeqs: 4, MaxNumBatchedTokens: 64, BlockSize: 4, NumBlocks: 40,
		MaxModelLen: 128, EnableChunkedPrefill: true, Policy: FCFS, EnablePrefixCaching: true})
	if err != nil {
		t.Fatal(err)
	}
	c := &orderConnector{s: s}
	if err := s.SetConnector(c, ConnectorConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(&Request{ID: "a", Prompt: make([]int64, 8), MaxTokens: 1, EOS: eosToken}); err != nil {
		t.Fatal(err)
	}
	if c.queued || c.requested {
		t.Errorf("on_new_request saw the request queued %v, recorded %v; vLLM calls it before both", c.queued, c.requested)
	}
	if s.waiting.len() != 1 || s.requests["a"] == nil {
		t.Errorf("after add_request the request is not queued and recorded")
	}
}

// hashConnector keeps the request it was told of and the block hashes it carried on arrival.
type hashConnector struct {
	loadingConnector
	r     *Request
	added int
}

func (c *hashConnector) MatchedTokens(*Request, int) (int, bool) { return 0, false }

func (c *hashConnector) OnNewRequest(r *Request) { c.r, c.added = r, len(r.BlockHashes()) }

// GIVEN a KV connector, with prefix caching on or off
// WHEN a request is added and generates
// THEN the connector reads the hash of every full block, of the prompt and then of the output too: a
// store of blocks by hash needs them whether or not the GPU pool caches prefixes.
func TestAConnectorReadsBlockHashesWithPrefixCachingOff(t *testing.T) {
	for _, caching := range []bool{true, false} {
		s, err := New(Config{MaxNumSeqs: 4, MaxNumBatchedTokens: 64, BlockSize: 4, NumBlocks: 40,
			MaxModelLen: 128, EnableChunkedPrefill: true, Policy: FCFS, EnablePrefixCaching: caching})
		if err != nil {
			t.Fatal(err)
		}
		c := &hashConnector{}
		if err := s.SetConnector(c, ConnectorConfig{}); err != nil {
			t.Fatal(err)
		}
		if err := s.Add(&Request{ID: "a", Prompt: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9}, MaxTokens: 4, EOS: eosToken}); err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			out := s.Schedule()
			s.Update(out, map[string][]int64{"a": {int64(10 + i)}})
		}
		if finished := len(c.r.BlockHashes()); c.added != 2 || finished != 3 {
			t.Errorf("prefix caching %v: the connector read %d hashes at arrival and %d at the finish, want 2 and 3", caching, c.added, finished)
		}
	}
}
