# Porting an attention family to the Go step IR (EXPERIMENTAL)

A family is one Python file and one Go file. You add both and edit nothing else: no table entry, no change to `expstep.go`, `fa3.go`, `stepir.py` or the recipes. The integrator owns the schema, the generator, the shared evaluator and the flags. FA3 is the worked template: `step/stepir.py` `fa3_template` on the Python side, `fa3.go` on the Go side.

## What the IR holds and what a family adds

The generator, `step/stepir.py`, lowers one deployment (one init document plus `--ep` and `--recipe`) into JSON with these parts:

- **Token tables.** Every op whose `op.key(geo)` depends only on the mode, T or B.
- **compose.** The replays, the chain and the update terms.
- **chip.** The chip constants.
- **templates.** A list, one entry per op that the tables cannot hold. These are context-dependent attention ops and 2-D ops.

A template is the op's head plus your constants:

```json
{"family": "mla", "name": "L:attn_moe/mla_decode", "rep": 61.0, "ctx": true, ...your constants...}
```

The fields mean:

- `rep`: the op's multiplicity per step. Your `price` multiplies by it.
- `ctx`: true if the op is priced in FULL (CUDA-graph) mode too. That is true of every op whose key reads the contexts. Look at the op's `key()` in the recipe and set `ctx` to what the Python does in FULL mode.

**Constants must be independent of θ.** They are shapes, head counts, dtypes, tile choices, page sizes and chip numbers, never a priced second. Format v3 (below) prices the IR with a θ given at run time. A template that bakes in θ will then be wrong without any visible error. Read every coefficient through `e *coefs` at price time, or at load through `m.e`, as FA3's `tabulate` does.

## Per-cell parameters: never hard-code

Every per-cell configuration choice comes from the recipe's own values. Your `template()` reads it from the op's closure or the recipe cfg (`sm.cfg`) and writes it into the template. Your Go code reads it from the template. Hard-coding a choice is a bug even when every current cell agrees on it. The choices are:

- KV block or page size (16 vs 64)
- attention backend (FLASHINFER vs FLASH_ATTN)
- MoE kernel (Marlin MXFP4 / MxFp8 / WNA16, Triton defaults, FLASHINFER_CUTLASS)
- compile mode (torch.compile off under breakable cudagraph)
- sampler path

The FPM agent is adding these as recipe inputs (e2e/CONFIG_AUDIT.md). The integrator will name the IR fields once they land. Until then, take each value from wherever the recipe reads it today, never from a constant. FA3 takes `page` from the closure, except on the pin, where the recipe itself fixes 64.

## Python side: `step/stepir_fam_<family>.py`

The generator loads this file automatically (`stepir._family_plugins`). It must define `template(sm, op) -> dict | None`:

- Return None for any op that is not yours.
- Recognise your op by its lowering closure, `op.lower.__qualname__`, e.g. `layers_kimi_k25.<locals>.dec`.
- Read the constants from the closure's cells with `stepir._cells(op.lower)` and from the recipe's module globals (`op.lower.__globals__`).
- Never call into the recipe to price anything.

## Go side: `expstep/<family>.go`

```go
func init() { families["mla"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) { ... } }

type Op interface {
	price(e *coefs, g *geo, reqs []engine.Scheduled) (G, H float64) // rep * (GPU, host) seconds of this op
	clone() Op                                                       // a copy that owns its scratch buffers
}
```

- **The builder.** Validate every constant and refuse anything malformed. Precompute whatever depends only on the constants and θ (`m.e` is ready at load).
- **The aggregates.** The geometry `g` holds what `recipes/*.py geometry()` computes, as integer sums with half-to-even rounding (`roundEven`): `mode, B, T, Bd, Td, qd, ctxd, Bp, Pp, sqp, skp, skpMax, pfx, Tg, graph, agraph`. If the Python geometry has a field that `g` lacks (e.g. kimi `g["mla"]`), compute it in your op from `reqs` (`Tokens` = new, `Computed` = ctx). A request is a decode iff `Tokens <= q && Computed > 0`. Do not add fields to `geo`.
- **Launches.** Price launches with `newLaunch()` and the field names in `waves.go`, through `e.one(&l)` or `e.seq(ls)`. This is the waves form of `launch.py`: `smax`, `pow1`, `fmax`. The launch fields must equal, field by field, the rows that the Python lowering emits for the same key.
- **No allocation in `price`.** Use buffers that the op owns (`clone` copies them). The target is under 1 µs per step over all ops.
- **Sums.** Summation order can differ from pandas, but only at the ulp level. Do not reorder anything that is not a sum.
- **File header.** `// Original to blis-vllm. EXPERIMENTAL ...`, citing the recipe function and the lowering lines you ported.

## Parity: the gate for every family

From `substrate/registry/experiments/invariance`, with `OMP_NUM_THREADS=4` and the venv Python:

```bash
# 1. the cell's init document (any blis run/replay of the cell's documents)
blis run ... --exp-step-ir-init /tmp/x/init.jsonl --horizon 1000000
# 2. the IR; it exits 3 naming any op that has no template
python step/stepir.py --init-file /tmp/x/init.jsonl --ep EP --recipe vllm-X --theta T --out /tmp/x/ir.json [--check steps.jsonl]
# 3. Python reference prices on real batches (a steplog) plus synthetic batches
python step/stepir_ref.py --init-file /tmp/x/init.jsonl --ep EP --recipe vllm-X --theta T \
    --batches steps.jsonl --synth 3000 --out /tmp/x/ref.jsonl
# 4. Go against Python, per step
EXPSTEP_PARITY_IR=/tmp/x/ir.json EXPSTEP_PARITY_REF=/tmp/x/ref.jsonl \
    go test ./engines/vllm/vllmengine/expstep/ -run TestParityExternal -v
```

- **Per-step gate.** The maximum relative difference must be ≤ 1e-12 on every batch, decode, mixed and prefill alike, across all modes. The test also lists every µs-rounding flip (a step that rounds to a different µs between Go and Python); report each one with its values.
- **e2e gate.** A Result is byte-identical to the Python step model's iff every step of the run rounds to the Python price's microsecond. The pipe hook is retired: freeze a cell's real batches with their `stepir_ref.py --batches ... --synth 0` prices as `testdata/frozen/<cell>_ref.jsonl.gz` next to its IR (`<cell>_ir.json`); `TestFrozenPipeReference` checks every batch. The IR's composition is checked against stepmodel by stepir.py itself (300 sampled batches, relative 1e-12).
- **Speed.** Add a `Benchmark<Family>` in your `_test.go` and give the ns per step.
- **Classify first.** `stepir.build(..., classify_only=True)` lists each op's dependency. An op that is not `(mode, T, B)` and has no template is the one you port.

## Format v3 (in progress: write against it now)

Today (v2; v2 added the recipe composition terms t_drv and pyops to v1) the token tables hold seconds priced with the generator's θ. v3 stores θ-independent launch rows per table key. Go prices them at load with a θ given by `--exp-step-theta <file>`, which the Result records next to the IR's sha256. An IR is then built once per (deployment, lowering hash), and a θ change rebuilds nothing.

v3 does not change templates, and v2 code ports as is, provided your constants are θ-free and your Go code reads θ only through `coefs`.
