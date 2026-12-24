// Original to blis-sglang.

// Package frontend holds the decisions SGLang's HTTP frontend makes about a prompt before the
// scheduler sees it. It decides what work is done; the cost model prices that work.
package frontend

import (
	"container/list"
	"encoding/binary"
	"hash/maphash"
)

// Limits of the prompt-segment cache (entrypoints/openai/parallel_prompt_encode.py:57-58@v0.5.23,
// unchanged at v1.0.0). A segment above MaxSegmentTokens is encoded again on every request.
const (
	MaxCachedTokens  = 1 << 20
	MaxSegmentTokens = MaxCachedTokens / 8
)

// SegmentCache is _SegmentEncoder's cache: least recently used, keyed by a chat message's text
// (here its tokens), bounded by the tokens it holds.
type SegmentCache struct {
	seed    maphash.Seed
	entries map[uint64]*list.Element
	recency *list.List // front is most recent
	tokens  int
}

type segment struct {
	key    uint64
	tokens int
}

// NewSegmentCache returns an empty cache.
func NewSegmentCache() *SegmentCache {
	return &SegmentCache{seed: maphash.MakeSeed(), entries: map[uint64]*list.Element{}, recency: list.New()}
}

// Encode returns how many of the prompt's tokens the tokenizer produces for this request: those of
// the messages the cache does not hold. starts are the messages' first tokens, ascending; what
// precedes the first is a segment of its own. A message that occurs twice is encoded once.
func (c *SegmentCache) Encode(prompt, starts []int32) int {
	var missing []segment
	seen := map[uint64]bool{}
	from := 0
	visit := func(to int) {
		if to <= from {
			return
		}
		s := segment{key: c.key(prompt[from:to]), tokens: to - from}
		from = to
		if e, ok := c.entries[s.key]; ok {
			c.recency.MoveToFront(e)
		} else if !seen[s.key] {
			seen[s.key] = true
			missing = append(missing, s)
		}
	}
	for _, at := range starts {
		visit(min(int(at), len(prompt)))
	}
	visit(len(prompt))

	encoded := 0
	for _, s := range missing {
		encoded += s.tokens
		if s.tokens <= MaxSegmentTokens {
			c.entries[s.key] = c.recency.PushFront(s)
			c.tokens += s.tokens
		}
	}
	for c.tokens > MaxCachedTokens {
		s := c.recency.Remove(c.recency.Back()).(segment)
		delete(c.entries, s.key)
		c.tokens -= s.tokens
	}
	return encoded
}

func (c *SegmentCache) key(tokens []int32) uint64 {
	var h maphash.Hash
	h.SetSeed(c.seed)
	var b [4]byte
	for _, t := range tokens {
		binary.LittleEndian.PutUint32(b[:], uint32(t))
		_, _ = h.Write(b[:])
	}
	return h.Sum64()
}
