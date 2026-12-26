// Original to blis-sglang.

// Package frontend holds the decisions SGLang's HTTP frontend makes about a prompt before the
// scheduler sees it. It decides what work is done; the cost model prices that work.
package frontend

import (
	"container/list"
	"encoding/binary"
	"hash/maphash"
	"strings"
)

// Limits of the prompt-segment cache (entrypoints/openai/parallel_prompt_encode.py:57-58@v0.5.23,
// unchanged at v1.0.0). A segment above MaxSegmentTokens is encoded again on every request.
const (
	MaxCachedTokens  = 1 << 20
	MaxSegmentTokens = MaxCachedTokens / 8
)

// RendersSegments reports whether SGLang renders the checkpoint's chats with a Python template, the only renderer that hands
// a prompt over message by message and so the only one whose tokens are cached; a Jinja template's prompt is one text, and is
// tokenized whole, if in pieces (_apply_jinja_template, serving_chat.py:2307-2333@v0.5.23, and the same lines of v1.0.0). The Python templates
// are GLM-5.3's and GLM-5.3-Flash's (resolve_python_chat_template, parser/python_chat_template.py:75-112). GLM-5 to GLM-5.2 share
// GLM-5.3's class and differ in their template file, which the catalog does not hold, so the checkpoint's name tells them apart.
func RendersSegments(architecture, checkpoint string) bool {
	switch architecture {
	case "Glm5NextForConditionalGeneration":
		return true
	case "GlmMoeDsaForCausalLM":
		return strings.HasPrefix(checkpoint, "glm-5.3")
	}
	return false
}

// How a long prompt is cut (entrypoints/openai/parallel_prompt_encode.py:51-54, 175-215 and environ.py:1522-1525@v0.5.22, unchanged
// at v1.0.0): from minPieceChars*16 characters on, into pieces of at least minPieceChars, maxPieces of them at most. The
// limits are in characters, and charsPerToken turns the prompt's tokens into them.
const (
	minPieceChars = 2048
	maxPieces     = 64
	charsPerToken = 4
)

// EncodesInPieces reports whether SGLang encodes the architecture's long chat prompts in pieces, on all of the tokenizer's
// threads. It takes a Jinja template, the split pattern the pieces' ends were proven for, which is GLM's among the models
// here, and a class that reads text alone: for a multimodal one the frontend turns the tokenizer's threads off
// (TOKENIZERS_PARALLELISM, managers/tokenizer_manager.py:620@v0.5.22).
func EncodesInPieces(architecture string) bool {
	return architecture == "Glm4MoeForCausalLM" || architecture == "GlmMoeDsaForCausalLM"
}

// LongestPiece is the tokens of the longest piece of a prompt of that many, which is when its encoding ends: a server has
// more cores than a prompt has pieces.
func LongestPiece(tokens int) int {
	chars := tokens * charsPerToken
	if chars < 16*minPieceChars {
		return tokens
	}
	pieces := min(maxPieces, chars/minPieceChars)
	return (tokens + pieces - 1) / pieces
}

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
