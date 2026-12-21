package score

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// VLLMLog is what a vLLM server log states about the run (DESIGN_R4 8.5.1): the engine flags the
// run set, the backends the engine selected, how many times an engine started, and the load the
// engine's periodic stats line saw. Each fact keeps the log's own [file.py:line] tag, which
// names the vLLM source line that printed it at the run's version.
type VLLMLog struct {
	Version string
	// NonDefault are the flags of the "non-default args" line, as parsed Python values.
	NonDefault map[string]any
	// NonDefaultAt is that line's [file:line] tag.
	NonDefaultAt string
	// Backends are the selected backends by role ("attention", "moe", "all_reduce"), each a
	// sorted set of the names the ranks logged, and the tag that printed them.
	Backends   map[string][]string
	BackendsAt map[string]string
	// EngineStarts counts "Initializing a V1 LLM engine" lines: a restart between repetitions
	// shows as more than one.
	EngineStarts int
	// MaxInFlight is the largest Running + Waiting of the stats lines, with the KV usage at it;
	// Samples is how many stats lines there were.
	MaxInFlight, MaxWaiting int
	KVAtMax                 float64
	Samples                 int
	// AutoEnv are the environment variables the engine says it set itself ("Auto-enabling X=1",
	// vllm/config/vllm.py:939-944@3b3ffc97), with the tag that printed each.
	AutoEnv, AutoEnvAt map[string]string
	// MoEDefaultConfig is the tuned fused-MoE config file the engine looked for and did not find
	// ("Using default MoE config ... Config file not found at <path>", fused_moe.py get_moe_configs),
	// by its file name, and the tag that printed it; "" when no such line.
	MoEDefaultConfig, MoEDefaultConfigAt string
	// FP8Linear is the block-FP8 linear kernel the engine selected ("Selected <Kernel> for
	// Fp8LinearMethod", kernels/linear/__init__.py:393-600@3b3ffc97), and the tag that printed it.
	FP8Linear, FP8LinearAt string
	// Started: the log prints "Application startup complete" (uvicorn, after the engine is up).
	Started bool
	// Rejected counts the requests the API server answered with a status of 400 or more, and
	// RejectedExample is the first such line's status text.
	Rejected        int
	RejectedExample string
	// Engines are the per-engine load samples ("Engine 000:" prefix; "" when the line names none),
	// over the stats lines with Running + Waiting > 0.
	Engines map[string]*EngineLoad
}

// EngineLoad is one engine's active stats lines: how many, and the sums of their Running and
// Waiting counts.
type EngineLoad struct {
	N               int
	SumRun, SumWait int
	// WaitZero counts the lines that show no waiting request.
	WaitZero int
}

var (
	vlTag        = regexp.MustCompile(`\[([A-Za-z0-9_]+\.py:\d+)\]`)
	vlVersion    = regexp.MustCompile(`Initializing a V1 LLM engine \(v([^)]+)\)`)
	vlAttention  = regexp.MustCompile(`Using ([A-Z0-9_]+) attention backend`)
	vlMoE        = regexp.MustCompile(`Using '?([A-Za-z0-9_]+)'? ([A-Za-z0-9]+) MoE backend`)
	vlWNA16      = regexp.MustCompile(`Using (Marlin) backend for WNA16 MoE`)
	vlAllReduce  = regexp.MustCompile(`Using \[([^\]]*)\] all-reduce backends \(in dispatch order\) for group 'tp:0'`)
	vlAutoEnv    = regexp.MustCompile(`Auto-enabling ([A-Z][A-Z0-9_]*)=([^ .]+)\.`)
	vlMoEDefault = regexp.MustCompile(`Using default MoE config\..*Config file not found at (\S+\.json)`)
	vlStats      = regexp.MustCompile(`Running: (\d+) reqs, Waiting: (\d+) reqs, GPU KV cache usage: ([0-9.]+)%`)
	vlEngine     = regexp.MustCompile(`Engine (\d+):`)
	vlFP8Linear  = regexp.MustCompile(`Selected ([A-Za-z0-9_]+) for Fp8LinearMethod`)
	vlHTTPFail   = regexp.MustCompile(`"POST /v1/[^"]*" ([45]\d\d)\b`)
	vlNonDefault = "non-default args: "
)

// ParseVLLMLog reads a vLLM server log. A line it does not recognise is skipped: the log is
// mostly progress output. A "non-default args" dict that does not parse is an error, since
// it is the run's own statement of its flags.
func ParseVLLMLog(text string) (*VLLMLog, error) {
	l := &VLLMLog{Engines: map[string]*EngineLoad{}, Backends: map[string][]string{}, BackendsAt: map[string]string{}, AutoEnv: map[string]string{}, AutoEnvAt: map[string]string{}}
	tag := func(line string) string {
		if t := vlTag.FindStringSubmatch(line); t != nil {
			return t[1]
		}
		return ""
	}
	sets := map[string]map[string]bool{}
	add := func(role, name, line string) {
		if sets[role] == nil {
			sets[role] = map[string]bool{}
		}
		sets[role][name] = true
		if _, ok := l.BackendsAt[role]; !ok {
			if m := vlTag.FindStringSubmatch(line); m != nil {
				l.BackendsAt[role] = m[1]
			}
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, vlNonDefault); i >= 0 && l.NonDefault == nil {
			v, err := ParsePyLiteral(strings.TrimSpace(line[i+len(vlNonDefault):]))
			if err != nil {
				return nil, fmt.Errorf("server log: non-default args: %w", err)
			}
			m, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("server log: non-default args is not a dict")
			}
			l.NonDefault = m
			if t := vlTag.FindStringSubmatch(line); t != nil {
				l.NonDefaultAt = t[1]
			}
			continue
		}
		if m := vlVersion.FindStringSubmatch(line); m != nil {
			l.EngineStarts++
			if l.Version == "" {
				l.Version = m[1]
			}
		}
		if m := vlAttention.FindStringSubmatch(line); m != nil {
			add("attention", m[1], line)
		}
		if m := vlMoE.FindStringSubmatch(line); m != nil {
			add("moe", strings.ToUpper(m[1]), line)
		} else if m := vlWNA16.FindStringSubmatch(line); m != nil {
			add("moe", strings.ToUpper(m[1]), line)
		}
		if m := vlAllReduce.FindStringSubmatch(line); m != nil {
			first := strings.Trim(strings.TrimSpace(strings.Split(m[1], ",")[0]), "'\"")
			if first != "" {
				add("all_reduce", first, line)
			}
		}
		if m := vlAutoEnv.FindStringSubmatch(line); m != nil {
			if _, seen := l.AutoEnv[m[1]]; !seen {
				l.AutoEnv[m[1]], l.AutoEnvAt[m[1]] = m[2], tag(line)
			}
		}
		if m := vlMoEDefault.FindStringSubmatch(line); m != nil && l.MoEDefaultConfig == "" {
			l.MoEDefaultConfig, l.MoEDefaultConfigAt = m[1][strings.LastIndex(m[1], "/")+1:], tag(line)
		}
		if strings.Contains(line, "Application startup complete") {
			l.Started = true
		}
		if m := vlHTTPFail.FindStringSubmatch(line); m != nil {
			l.Rejected++
			if l.RejectedExample == "" {
				l.RejectedExample = "POST /v1 " + m[1]
			}
		}
		if m := vlFP8Linear.FindStringSubmatch(line); m != nil && l.FP8Linear == "" {
			l.FP8Linear, l.FP8LinearAt = m[1], tag(line)
		}
		if m := vlStats.FindStringSubmatch(line); m != nil {
			r, _ := strconv.Atoi(m[1])
			w, _ := strconv.Atoi(m[2])
			kv, _ := strconv.ParseFloat(m[3], 64)
			l.Samples++
			if r+w > 0 {
				eng := ""
				if e := vlEngine.FindStringSubmatch(line); e != nil {
					eng = e[1]
				}
				if l.Engines[eng] == nil {
					l.Engines[eng] = &EngineLoad{}
				}
				x := l.Engines[eng]
				x.N++
				x.SumRun += r
				x.SumWait += w
				if w == 0 {
					x.WaitZero++
				}
			}
			if r+w > l.MaxInFlight {
				l.MaxInFlight, l.KVAtMax = r+w, kv
			}
			l.MaxWaiting = max(l.MaxWaiting, w)
		}
	}
	for role, s := range sets {
		names := make([]string, 0, len(s))
		for n := range s {
			names = append(names, n)
		}
		sort.Strings(names)
		l.Backends[role] = names
	}
	return l, nil
}

// Enum is a Python enum member as repr prints it, <CompilationMode.VLLM_COMPILE: 3>: a setting
// stated by name or by value is the same member.
type Enum struct{ Class, Name, Value string }

var pyEnumRepr = regexp.MustCompile(`^<([A-Za-z_][A-Za-z0-9_]*)\.([A-Za-z_][A-Za-z0-9_]*): (.*)>$`)

// ParsePyLiteral parses a Python literal as vLLM prints its argument dicts: dicts, lists and
// tuples (as lists), strings, ints, floats, True, False, None, and a repr in angle brackets
// (an enum member, <CompilationMode.VLLM_COMPILE: 3>), which is kept as its text.
func ParsePyLiteral(s string) (any, error) {
	p := &pyParser{s: s}
	v, err := p.value()
	if err != nil {
		return nil, err
	}
	p.space()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("trailing text at %d", p.i)
	}
	return v, nil
}

type pyParser struct {
	s     string
	i     int
	depth int
}

func (p *pyParser) space() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t' || p.s[p.i] == '\n' || p.s[p.i] == '\r') {
		p.i++
	}
}

func (p *pyParser) value() (any, error) {
	p.space()
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected end")
	}
	if p.depth > 64 {
		return nil, fmt.Errorf("nested too deep")
	}
	switch p.s[p.i] {
	case '{':
		return p.dict()
	case '[':
		return p.list('[', ']')
	case '(':
		return p.list('(', ')')
	case '\'', '"':
		return p.str()
	case '<':
		j := strings.IndexByte(p.s[p.i:], '>')
		if j < 0 {
			return nil, fmt.Errorf("unclosed < at %d", p.i)
		}
		v := p.s[p.i : p.i+j+1]
		p.i += j + 1
		if m := pyEnumRepr.FindStringSubmatch(v); m != nil {
			return Enum{Class: m[1], Name: m[2], Value: strings.TrimSpace(m[3])}, nil
		}
		return v, nil
	}
	j := p.i
	for j < len(p.s) && !strings.ContainsRune(",:}])", rune(p.s[j])) && p.s[j] != ' ' {
		j++
	}
	tok := p.s[p.i:j]
	if tok == "" {
		return nil, fmt.Errorf("unexpected %q at %d", p.s[p.i], p.i)
	}
	p.i = j
	switch tok {
	case "True":
		return true, nil
	case "False":
		return false, nil
	case "None":
		return nil, nil
	}
	if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
		return float64(n), nil
	}
	if f, err := strconv.ParseFloat(tok, 64); err == nil {
		return f, nil
	}
	return tok, nil // a bare name (an enum or class printed without quotes)
}

func (p *pyParser) str() (string, error) {
	q := p.s[p.i]
	p.i++
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		switch {
		case c == '\\' && p.i+1 < len(p.s):
			b.WriteByte(p.s[p.i+1])
			p.i += 2
		case c == q:
			p.i++
			return b.String(), nil
		default:
			b.WriteByte(c)
			p.i++
		}
	}
	return "", fmt.Errorf("unclosed string")
}

func (p *pyParser) list(open, close byte) ([]any, error) {
	p.i++
	p.depth++
	defer func() { p.depth-- }()
	out := []any{}
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == close {
			p.i++
			return out, nil
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		if p.i < len(p.s) && p.s[p.i] == close {
			p.i++
			return out, nil
		}
		return nil, fmt.Errorf("expected , or %c at %d", close, p.i)
	}
}

func (p *pyParser) dict() (map[string]any, error) {
	p.i++
	p.depth++
	defer func() { p.depth-- }()
	out := map[string]any{}
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			return out, nil
		}
		k, err := p.value()
		if err != nil {
			return nil, err
		}
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return nil, fmt.Errorf("expected : at %d", p.i)
		}
		p.i++
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out[Text(k)] = v
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			return out, nil
		}
		return nil, fmt.Errorf("expected , or } at %d", p.i)
	}
}

// Flatten turns nested dicts into dotted keys: {"compilation_config": {"mode": 3}} is
// {"compilation_config.mode": 3}. Lists, scalars and empty dicts are leaves.
func Flatten(m map[string]any) map[string]any {
	out := map[string]any{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		if mm, ok := v.(map[string]any); ok && len(mm) > 0 {
			for k, x := range mm {
				walk(prefix+"."+k, x)
			}
			return
		}
		out[prefix] = v
	}
	for k, v := range m {
		walk(k, v)
	}
	return out
}
