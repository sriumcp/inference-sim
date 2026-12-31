// sim/engine_driver.go: the host half of an instance whose engine is reached only through
// blis-schemas' engine.Engine contract (#2021 B3, GOAL.md). The host keeps the clock, the event
// queue, the timeouts and the report; the engine makes every scheduling, KV-cache and output
// decision and prices its own steps.
package sim

import (
	"cmp"
	"container/heap"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/env"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/metrics"
)

// EngineDriverConfig is the host side of an engine-driven instance.
type EngineDriverConfig struct {
	// PriorityOf is the engine priority of an SLO class, in the engine contract's convention
	// (engine.Request.Priority: lower is more urgent). The driver sends it as the request's
	// Priority; an engine under a priority policy orders its queue and picks its preemption
	// victim by it, and an engine under fcfs ignores it. Nil sends every request at priority 0.
	// The class map lives at the build site (cmd), which knows the run's overrides.
	PriorityOf func(sloClass string) int
	// Environment is the cost model the driver asks what each transfer the engine starts
	// demands of the fabric (design 6.2, 6.3): for every engine.Transfer in a batch's
	// TransfersStarted the driver calls env.DemandFor(Environment, engine.Plan(), t), so an
	// offload-tier copy and a P/D pull are priced by one path, from the Move the engine states.
	// Required by an engine that starts a transfer, which must also implement engine.Planned;
	// an engine that starts none may leave it nil.
	Environment env.Environment
	// Horizon ends the run: no event after it runs.
	Horizon int64
	// PostDecodeFixedOverhead is the host's fixed per-request work at completion, in µs (the
	// latency backend's PostDecodeFixedOverhead), which a completion's end-to-end latency
	// includes, as the compatibility engine's report does.
	PostDecodeFixedOverhead int64
	// OutputTokenProcessingTime is the host's per-emitted-token work in µs (detokenization and
	// streaming). One thread of the server and one of the client hand a step's tokens on one after
	// another (handedOnAt), so a first token waits for those of the requests the step also ran.
	// No gap between tokens holds it.
	OutputTokenProcessingTime int64
	// QueueingTime is the host work before a request reaches the engine (tokenization and
	// prompt preprocessing), in µs; nil means none.
	QueueingTime func(req *Request) int64
	// Acceptance is the run's mean draft acceptance rate α in [0, 1], an input the simulator
	// owns (#2021 B3: spec-decode acceptance is an input). A request that verifies drafts in a
	// batch is told how many of them the target accepted (engine.Outcome.Accepted), by the
	// compatibility engine's deterministic carry: a mean of α x drafts per step, no RNG
	// (commitDecodeTokens). Zero accepts none.
	Acceptance float64
	// AcceptanceSpread is how far a request's own acceptance lies from the run's: the coefficient
	// of variation, over requests, of the verifies one output token takes. The driver then gives
	// each request a rate of its own (acceptanceLevels), whose mean over requests is Acceptance's.
	// Zero gives every request Acceptance. AcceptanceDrafts is the drafts a verify checks, which
	// bounds the rates; the spread needs it.
	AcceptanceSpread float64
	AcceptanceDrafts int
	// ResumeGapFromLastToken measures the gap before a preempted request's first token after it
	// resumes from its last token's emission (its arrival plus its TTFT and ITL so far), as the
	// compatibility engine's executeBatchStep does for a resumed prefill; off, from the end of
	// the last step that emitted for it. Only the compatibility engine's contract build sets it.
	ResumeGapFromLastToken bool
	// ScrapeEngineMetrics reads the engine's exported request counts, KV usage,
	// preemptions, LoRA adapters and five vLLM prompt and prefix-cache families
	// at their publication time. In snapshot mode, only engines with a direct
	// counter reader supply the prompt and prefix-cache counts.
	ScrapeEngineMetrics bool
	// ApplyAtStepStart applies a batch's results when its step starts, as the compatibility
	// engine's own host loop does (Simulator.Step executes a whole step at its start, so its
	// completions, first tokens and finishes reach the cluster then, stamped with the step's
	// end): the driver completes the batch at once, passing the step's end, as the contract allows
	// a simulator that applies results at a step's start. Only the compatibility engine's
	// contract build sets it.
	ApplyAtStepStart bool
	// StallSteps is the progress watchdog's limit (SIM-7), for each of its two counts: the run fails
	// when this many engine steps in a row emit no token and finish no request while the engine
	// holds work, or when this many schedules in a row run no forward pass while the engine still
	// asks to be stepped, with no token, finish, landed transfer or new request between them
	// (noteIdle). Zero means DefaultStallSteps.
	StallSteps int
	// StreamInterval is the API server's stream_interval (vllm/config/scheduler.py:313@3b3ffc97):
	// the client is sent a request's tokens in groups, not at every step. Zero and one deliver
	// at every step. Above one, the client sees the first output at once, then a group each time
	// StreamInterval tokens have accumulated since the last, and what is left when the request
	// finishes (RequestState.make_request_output, vllm/v1/engine/output_processor.py:406-425@3b3ffc97,
	// streaming in delta mode). What the client is sent is Request.ClientFirstTokens,
	// ClientITL and ClientChunk at every value, and the Result's itl_* series is read from them. The
	// engine's steps, sampling, TTFT, end-to-end latency and per-step ITL entries (Request.ITL)
	// are as without it.
	StreamInterval int
	// StreamExact sends a group only after a step that leaves the request exactly one token past a
	// multiple of StreamInterval (SGLang, output_streamer.py:328-333@297e54fd), in place of when that many
	// have accumulated. A step of n tokens passes over that count without stopping on it n-1 times in n, and
	// the client then waits for the next multiple. The driver knows a step's tokens as a steady mean and
	// not where each one ends, so it draws whether a step of several stops there (deliver).
	StreamExact bool
}

// DefaultStallSteps is the progress watchdog's limit when EngineDriverConfig.StallSteps is
// zero. A step that only computes prefill emits nothing, so the limit is far above the
// chunked-prefill steps of the longest prompt a model serves (a 10M-token prompt in 512-token
// chunks is about 20,000 steps). For schedules that run nothing it is about 1,000 s of an
// engine's 1 ms idle poll with nothing landing and nothing arriving, far above a wait on a
// transfer, which ends with its landing, or a wave's end of dummy steps.
const DefaultStallSteps = 1_000_000

// EngineDriver drives one engine.Engine from the host's event loop. It is the engine.Engine
// counterpart of Simulator: the same events reach it (arrivals, steps, timeouts), and it records
// the same report, but every engine decision is the engine's, through the contract only.
type EngineDriver struct {
	eng engine.Engine
	cfg EngineDriverConfig

	// lastEM is the last metrics state EngineMetricsAt returned and emSeq its publication number
	// (EngineMetrics.Seq); emSeen is false until the first.
	lastEM EngineMetrics
	emSeq  uint64
	emSeen bool

	Clock   int64
	Horizon int64
	Metrics *Metrics

	eventQueue EventQueue
	seqCounter int64

	// reqs are the requests the engine holds, by ID.
	reqs map[string]*driverReq
	// endLog is the end of every batch apply has applied, in order: the step ends a pending
	// decode run (driverReq.runStart) reads its gaps from.
	endLog []int64
	// inFlight are the batches scheduled and not yet completed, oldest first, each with when its
	// step ends.
	inFlight []driverBatch
	// gpuFreeAt is when the GPU finishes the last batch scheduled: the next one starts no earlier.
	gpuFreeAt int64
	// hostFreeAt is when the host has launched the last batch of an engine that states its host work (engine.HostLed).
	hostFreeAt int64
	// stageFreeAt is when each pipeline stage finishes the batch it holds, for an engine that
	// splits its steps by stage (engine.Pipelined); nil for one stage, where gpuFreeAt is the
	// one device's.
	stageFreeAt []int64
	// tierFreeAt is when the engine's offload-tier streams finish the transfers they hold, by
	// stream (direction, and owning rank for a data-parallel group): vLLM's CPU offload worker runs
	// stores and loads on separate handlers, each chaining its own transfers, and each DP rank runs
	// its own OffloadingConnector, so a rank's stream is its own (startTierTransfer, tierStreamOf).
	tierFreeAt map[tierStream]int64
	// tierQueue, tierRunning and tierOf serve a host that shares link capacity among tier copies
	// (OnTierPriced): the copies waiting for their stream, the copy each stream runs, and the
	// stream of each copy in flight.
	tierQueue   map[tierStream][]queuedTier
	tierRunning map[tierStream]bool
	tierOf      map[engine.TransferID]tierStream
	// recentStages are the last pipelined runner steps, newest last, at most one per stage: each
	// one's sampling requests, the requests its schedule freed and when it leaves the last stage
	// (timeBatch's T-pp dependency). Through an engine that counts its runner steps (RunnerSteps)
	// they include the schedules that ran nothing, which advance vLLM's slot ring too.
	recentStages []stagedBatch
	// runnerSteps is the engine's RunnerSteps after its last Schedule.
	runnerSteps int
	// emptyWait is when the slot an empty runner step waited on leaves the last stage: its
	// wait_event holds the main stream, so the next forward starts no earlier (noteEmptyStep).
	emptyWait int64
	// freedPending are the requests the engine finished since its last schedule, which the next
	// schedule's finished_req_ids frees on the runner (model_runner.py:1283-1297@3b3ffc97).
	freedPending map[string]bool
	// pipelineDrainsAt is when the last batch scheduled leaves the last stage, under a
	// pipelined engine.
	pipelineDrainsAt int64
	// unserved are the requests the engine failed before they emitted anything, dropped as
	// unservable (finish), whose pending deadline no longer applies.
	unserved map[string]bool
	// pendingWake is the wake the engine last reported (0 = none).
	pendingWake *driverWakeEvent
	// wakePastHorizon is whether the engine's last reported wake falls after the horizon, which
	// the driver does not schedule (WakesPastHorizon).
	wakePastHorizon bool
	// stage is the queue requests wait in before the engine admits them (INV-R1), nil when the
	// engine states none; admissionPlan is the plan its shape came from, which prices a request's
	// demand on it.
	stage         *AdmissionStage
	admissionPlan plan.PoolPlan
	// stepPending is set while a step is queued for after the current instant's arrivals.
	stepPending bool

	// OnRequestDone and OnFirstToken are the cluster's callbacks, as on Simulator.
	OnRequestDone func(req *Request, tick int64) []*Request
	OnFirstToken  func(req *Request, at int64)
	// OnRunState tells the cluster each time the engine starts running a request (running true)
	// or preempts it back to its queue (running false), the transitions of SIM-8's machine that
	// only the engine sees. Nil for a driver used without a cluster.
	OnRunState func(req *Request, running bool)

	stepIdx int
	// preEventClock is the clock before the event running now (a group's dummy-only step restores
	// it, kickGroup).
	preEventClock int64
	// kvEventSink receives the engine's prefix-cache changes (SetKVEventSink); nil when none.
	kvEventSink func(at int64, events []KVEvent)

	// P/D handoffs (engine_driver_handoff.go): remote are the decode sub-requests the engine
	// holds before their pull lands, pulls the pulls in flight, and holds the KV the engine keeps
	// for a peer's pull, all by request ID. OnPullPriced receives a pull the engine started,
	// already priced: its demand on the fabric (the Environment's answer to the engine's Move),
	// which the host shares among the pulls in flight and completes (LandRemote). The driver
	// prices; the host only decides when the pull ends.
	remote map[string]*Request
	pulls  map[string]engine.TransferID
	// levels are the acceptance rates requests take in turn (acceptanceLevels), nil when all take the
	// run's; accepting counts the requests given one; remoteRates holds a handoff's until it lands.
	levels       []float64
	accepting    int
	remoteRates  map[string]float64
	holds        map[string]engine.Handoff
	OnPullPriced func(req *Request, pulledTokens, blocks int64, demand kernel.TransferDemand, at int64)
	// OnTierPriced, when set, receives an offload-tier copy at the instant it starts moving, with
	// its demand on the fabric: the host shares link capacity among the copies and the pulls in
	// flight, and reports the copy landed (TierLanded). Copies of one kind still move one after
	// another, as the engine's stream does. Unset, a copy takes its demand alone (TierTicks).
	OnTierPriced func(id engine.TransferID, demand kernel.TransferDemand, at int64)
	// OnPeerWritePriced, when set, receives an engine's WRITE to a peer at the instant it starts,
	// with its demand: the host shares link capacity with it and reports it landed
	// (PeerWriteLanded). request is the request the WRITE serves (engine.Transfer.Request): for a
	// disaggregated handoff over the p2p tier, the kv_request_id the orchestrator allocated. Unset,
	// a WRITE takes its demand alone (TierTicks).
	OnPeerWritePriced func(id engine.TransferID, request string, demand kernel.TransferDemand, at int64)
	// peerRouter carries the engine's peer messages (engine.Peered).
	peerRouter PeerRouter
	// peerWrites are the WRITEs in flight, each with the request it serves; a WRITE whose request
	// was aborted keeps its entry with "" so that its landing is not reported to the engine.
	peerWrites map[engine.TransferID]string
	// legs are the push-model legs (engine_driver_push.go) injected and not yet handed to the engine.
	legs map[string]*pushLeg

	// stalledSteps counts the steps since one last emitted a token or finished a request, and
	// stallErr is the watchdog's error once the count passes the limit (SIM-7).
	stalledSteps int
	stallErr     error
	// idleSteps counts the schedules in a row that ran no forward pass, since the engine last ran
	// one, emitted a token, finished a request, saw a transfer land or took a new request: an
	// engine that only polls idle while it asks to be stepped makes no progress that stalledSteps
	// sees (SIM-7, inference-sim#2927).
	idleSteps int
	// refused is the engine's refusal that ended its run (engineRefused): nothing is scheduled after it.
	refused error
	// refusal is what engineRefused recorded for the Result: when, the cause and how many it held and how many it dropped.
	refusal *EngineRefusal

	// A data-parallel group with one instance per rank (engine_driver_group.go): leader is rank
	// 0's driver for a member, nil for the leader or an engine of its own; members are the
	// leader's other ranks' drivers, in rank order. groupInFlight are the leader's lockstep steps
	// scheduled and not yet completed, oldest first (the group analog of inFlight): the leader
	// keeps each step's batch in flight and completes it at its step's end (driverGroupStepEnd),
	// mirroring the normal driver's inFlight/driverStepEnd.
	leader  *EngineDriver
	members []*EngineDriver
	// delta drives an engine that states deltas (deltaDriver).
	delta         deltaDriver
	groupInFlight []groupBatch
	// windowSteps counts the step ends run inside an earlier event (ProcessNextEventWithin).
	windowSteps int
	// taken counts the requests that reached the driver (driverReq.seq).
	taken int
	// fp is the driver's fast-path accounting (fastpath.go).
	fp driverFastPath
}

type driverReq struct {
	req *Request
	// seq numbers the driver's requests in the order they reached it.
	seq int
	// timeout is the request's pending client-deadline event, nil without one (dropReq).
	timeout *driverTimeoutEvent
	// prefillLen is the runner's prefill_len for the request, its prompt plus the outputs before
	// its last admission (states.py:104-110@3b3ffc97); 0 until the driver times a batch for it.
	prefillLen   int
	scheduledIdx int
	lastEnd      int64 // the end of the last step that emitted a token for the request
	emitted      int
	sent         int        // tokens delivered to the client (StreamInterval groups them)
	clientEnd    int64      // the end of the step that delivered the last of them
	exact        *rand.Rand // the draws of StreamExact, nil before the first
	acceptCarry  float64    // the fraction of an accepted draft the request is owed
	acceptance   float64    // the request's own acceptance rate, 0 for the run's
	resumed      bool       // preempted after its first token, not yet emitting again
	// A run of one-token decode steps not yet written to the request's ITL, ClientITL and
	// ClientChunk lists (flushRun): the steps are endLog[runStart:runStart+runLen], the first
	// one's gap measured from runPrev. Writing a long decode's gaps once, in order, instead of
	// one entry per request per step leaves every list and value as before.
	runStart, runLen int
	runPrev          int64
	// synced is the emitted count last written to the request's Metrics.Requests entry
	// (syncEmitted); the entry is read only once the request leaves the driver or the run ends.
	synced int
	// stints are the request's runs as a steady decoder of delta batches not yet written to the
	// fields above (settle), by the driver's batch sequence number (deltaDriver), oldest first;
	// settled is the first sequence number not yet written.
	stints []steadyStint
	// past are the last two stints that ended and were written, kept for steadyMember: a free
	// asks whether the request ran as a steady decoder in a batch of the last pp runner steps.
	past       [2]steadyStint
	settled    int
	lookedUp   bool // its first admission's prefix-cache lookup is recorded
	prefillLeg bool // the prefill leg of a push-model pair: it ends with its transfer, not as a client response
	remote     bool // a decode sub-request whose prompt a peer's prefill computed (LandRemote)
}

type driverBatch struct {
	b   engine.Batch
	end int64
	// seq is the batch's sequence number when the engine stated it as a delta (deltaDriver), -1
	// otherwise.
	seq int
}

// deltaDriver is how a driver drives an engine that states its batches and results as deltas
// (engine.DeltaScheduler and engine.DeltaCompleter; RFC "delta engine contract", H4). A steady
// decoder's tokens are written lazily: the driver keeps, per request, the runs of delta batches
// it was steady in (driverReq.stints) and writes the one-token steps they stand for (settle) only
// when something reads the request -- an explicit entry of a result, a preemption, an admission,
// a finish, a drop, the run's end. The writes are the ones apply makes for a one-token decode
// step, in the same order, so the request's books are those of the full-batch path. Only an engine
// of its own uses it, or a data-parallel group's leader and members, each driver applying its
// rank's share of the group's delta (groupDeltas, engine_driver_group.go).
type deltaDriver struct {
	decided bool
	s       engine.DeltaScheduler
	c       engine.DeltaCompleter
	// issued is the next batch's sequence number and done the number of batches applied;
	// ends[q] is batch q's index in endLog.
	issued, done int
	ends         []int
	// widths[q] is batch q's steady width (engine.SteadyDelta.RowWidth): above one, its steady
	// decoders verified drafts and each emitted one token plus those its carry accepted.
	widths []int32
	// laneOf[q] is batch q's lane (engine.SteadyDelta.Lane), kept once an engine states a lane
	// other than zero (multi): a pipelined engine's batches rotate through lanes, and a steady
	// decoder runs the batches of its own lane only.
	laneOf []uint8
	multi  bool
	// rule is the acceptance rule every delta batch's outcome states (engine.Outcome.Steady).
	rule engine.SteadyOutcome
	// grouped is set on every driver of a data-parallel group whose leader steps the group by
	// deltas (groupDeltas): each driver's share of a lockstep step is a delta of its own, issued
	// and applied by sequence number as an engine's. gs and gc are the leader's engine's.
	grouped bool
	gs      engine.DeltaScheduler
	gc      engine.DeltaCompleter
}

// steadyStint is a run of a request's steady entries: the delta batches from..to-1 (to is
// openStint while the run lasts).
type steadyStint struct {
	from, to int
	lane     uint8
}

const openStint = math.MaxInt

// deltas reports whether d drives its engine by deltas. It decides once, at the first step, when
// the driver's group membership is settled, and keeps the answer for the engine's life (the
// contract: deltas for every Schedule and Complete, or none). A driver that groups a request's
// tokens for the client (StreamInterval above one) writes a steady decoder's groups when it
// settles the request (cover), as apply writes them step by step.
func (d *EngineDriver) deltas() bool {
	if !d.delta.decided {
		d.delta.decided = true
		if d.leader == nil && len(d.members) == 0 {
			// NewEngineDriver refused an engine with half the capability.
			d.delta.s, d.delta.c, _ = engine.Deltas(d.eng)
			if !deltasEnabled {
				d.delta.s, d.delta.c = nil, nil
				d.fp.refusal = RefusalDeltasOff
			} else if d.delta.s == nil {
				d.fp.refusal = engine.DeltaRefusal(d.eng)
			}
		}
	} else if d.delta.s != nil && (d.leader != nil || len(d.members) > 0) {
		panic("engine driver: an engine driven by deltas joined a data-parallel group")
	}
	return d.delta.s != nil
}

// scheduleBatch is the engine's next batch: a delta when d drives the engine by deltas.
func (d *EngineDriver) scheduleBatch(now int64) (engine.Batch, error) {
	if !d.deltas() {
		return d.eng.Schedule(now)
	}
	return d.delta.s.ScheduleDelta(now)
}

// issue gives a non-empty batch scheduleBatch returned its sequence number, -1 for a full batch,
// and starts and ends the steady runs its delta states.
func (d *EngineDriver) issue(b engine.Batch, now int64) int {
	if d.delta.s == nil && !d.delta.grouped {
		return -1
	}
	seq := d.delta.issued
	d.delta.issued++
	if b.Steady == nil {
		panic(fmt.Sprintf("engine driver: ScheduleDelta at %d returned a batch without Steady", now))
	}
	lane := uint8(b.Steady.Lane)
	if b.Steady.Lane < 0 || b.Steady.Lane > math.MaxUint8 {
		panic(fmt.Sprintf("engine driver: batch %d states lane %d", b.ID, b.Steady.Lane))
	}
	if lane != 0 && !d.delta.multi {
		d.delta.multi = true
		d.delta.laneOf = make([]uint8, seq)
	}
	if d.delta.multi {
		d.delta.laneOf = append(d.delta.laneOf, lane)
	}
	for _, id := range b.Steady.Left {
		r := d.reqs[id]
		if r == nil {
			continue // dropped while steady
		}
		i := openStintOf(r, lane)
		if i < 0 {
			panic(fmt.Sprintf("engine driver: batch %d: %s left the steady decoders it was not among", b.ID, id))
		}
		r.stints[i].to = seq
	}
	for _, sc := range b.Steady.Joined {
		r := d.reqs[sc.ID]
		if r == nil {
			continue
		}
		if openStintOf(r, lane) >= 0 {
			panic(fmt.Sprintf("engine driver: batch %d: %s joined the steady decoders it was among", b.ID, sc.ID))
		}
		r.stints = append(r.stints, steadyStint{from: seq, to: openStint, lane: lane})
	}
	return seq
}

// openStintOf is the index of r's open stint in lane, -1 when it has none.
func openStintOf(r *driverReq, lane uint8) int {
	for i := len(r.stints) - 1; i >= 0; i-- {
		if r.stints[i].to == openStint && r.stints[i].lane == lane {
			return i
		}
	}
	return -1
}

// completeBatch is the engine's result for a batch scheduleBatch returned: a delta when the batch
// was.
func (d *EngineDriver) completeBatch(fb driverBatch, outcome engine.Outcome, end int64) (engine.Result, error) {
	if fb.seq < 0 {
		return d.eng.Complete(fb.b.ID, outcome, end)
	}
	return d.delta.c.CompleteDelta(fb.b.ID, outcome, end)
}

// applySteady books delta batch seq's result before apply reads its explicit entries: each
// request the result names (its Except, Emitted and Finished) first has its earlier steady steps
// written, and states this step itself; every other steady decoder of the batch emitted one token,
// written when it is next read.
func (d *EngineDriver) applySteady(b engine.Batch, res engine.Result, seq, cur int) {
	if seq != d.delta.done || len(d.delta.ends) != seq {
		panic(fmt.Sprintf("engine driver: delta batch %d applied out of order", seq))
	}
	d.delta.ends = append(d.delta.ends, cur)
	w := 1
	if b.Steady != nil {
		w = b.Steady.RowWidth()
	}
	d.delta.widths = append(d.delta.widths, int32(w))
	explicit := func(id string) {
		if r := d.reqs[id]; r != nil {
			d.settle(r, seq)
			r.settled = max(r.settled, seq+1)
		}
	}
	except := 0
	if res.Steady != nil {
		except = len(res.Steady.Except)
		for _, id := range res.Steady.Except {
			explicit(id)
			if r := d.reqs[id]; r != nil && w > 1 {
				// A steady drafter the result lists: its verify here takes its step of the
				// carry, and apply writes what it emitted, which the carry must state unless
				// the request finished (its output may end before what it accepted) or its row
				// emitted nothing (retracted, or finished, while the pass ran).
				var n int
				r.acceptCarry, n = d.delta.rule.For(r.acceptance).AcceptStep(r.acceptCarry, w-1)
				if got := res.Emitted[id]; got != 0 && got != 1+n && !finishedIn(res, id) {
					panic(fmt.Sprintf("engine driver: batch %d: steady drafter %s emitted %d, its carry accepts %d drafts", b.ID, id, got, n))
				}
			}
		}
	}
	for id := range res.Emitted {
		explicit(id)
	}
	for _, f := range res.Finished {
		explicit(f.ID)
	}
	d.delta.done = seq + 1
	if b.Steady != nil && b.Steady.Count > except {
		d.noteProgress()
	}
}

// view writes r's steady steps of the batches applied so far (settle): what any reader of r's
// emitted count, last token time or latency lists sees first.
func (d *EngineDriver) view(r *driverReq) {
	if len(r.stints) > 0 {
		d.settle(r, d.delta.done)
	}
}

// settle writes r's steady steps in batches before seq: each a one-token decode step, written as
// apply writes one (a run of one-token steps, flushRun).
func (d *EngineDriver) settle(r *driverReq, seq int) {
	keep := r.stints[:0]
	for _, st := range r.stints {
		from, to := max(st.from, r.settled), min(st.to, seq)
		if to > from {
			d.cover(r, st.lane, from, to)
		}
		if st.to > seq {
			keep = append(keep, st)
		} else {
			r.past[0], r.past[1] = r.past[1], st
		}
	}
	clear(r.stints[len(keep):])
	r.stints = keep
	if len(keep) == 0 {
		r.stints = nil
	}
	r.settled = max(r.settled, seq)
}

// steadyMember reports whether r ran as a steady decoder in the delta batch seq, which is in lane.
func (d *EngineDriver) steadyMember(r *driverReq, seq int, lane uint8) bool {
	in := func(st steadyStint) bool { return st.lane == lane && st.from <= seq && seq < st.to }
	for _, st := range r.stints {
		if in(st) {
			return true
		}
	}
	return in(r.past[0]) || in(r.past[1])
}

// cover writes delta batches from..to-1 as r's one-token decode steps. They are applied in order,
// one endLog entry each, so their entries are consecutive.
func (d *EngineDriver) cover(r *driverReq, lane uint8, from, to int) {
	if d.delta.multi {
		d.coverLane(r, lane, from, to)
		return
	}
	e0, k := d.delta.ends[from], to-from
	if d.delta.ends[to-1] != e0+k-1 {
		panic("engine driver: delta batches without consecutive step ends")
	}
	if d.cfg.ResumeGapFromLastToken && r.resumed {
		panic(fmt.Sprintf("engine driver: %s resumed as a steady decoder", r.req.ID))
	}
	if d.delta.wide(from, to) {
		// Steady drafters: each verify emits one token plus the drafts its carry accepts, in
		// verify order (RFC delta-engine-contract, section 5, A4, step 4).
		for q := from; q < to; q++ {
			d.decodeStep(r, e0+q-from, d.steadyTokens(r, q))
		}
		return
	}
	if d.cfg.StreamInterval > 1 {
		// Grouped delivery: each step is written as apply writes a grouped one-token step, its
		// own ITL entry (not a client chunk), then the client's view (deliver), which sends a
		// group each time StreamInterval tokens have accumulated.
		for _, end := range d.endLog[e0 : e0+k] {
			gap := end - r.lastEnd
			r.resumed = false
			r.req.AppendStepGap(gap, 1, false)
			r.lastEnd = end
			d.deliver(r, 1, end, false, gap)
			r.emitted++
		}
		return
	}
	if r.runLen > 0 && (r.runStart+r.runLen != e0 || r.lastEnd != d.endLog[e0-1]) {
		d.flushRun(r)
	}
	if r.runLen == 0 {
		r.runStart, r.runPrev = e0, r.lastEnd
	}
	r.runLen += k
	r.resumed = false
	r.lastEnd = d.endLog[e0+k-1]
	r.emitted += k
}

// steadyTokens is what r emitted as a steady decoder of delta batch q: one token, and under steady
// drafters those its carry, stepped here, accepts beside it.
func (d *EngineDriver) steadyTokens(r *driverReq, q int) int {
	k := 1
	if w := int(d.delta.widths[q]); w > 1 {
		var n int
		r.acceptCarry, n = d.delta.rule.For(r.acceptance).AcceptStep(r.acceptCarry, w-1)
		k += n
	}
	return k
}

// coverLane is cover for an engine whose batches rotate through lanes: r's steady steps are the
// batches of its lane in from..to-1, which are not consecutive, each written as apply writes a
// decode step of its tokens.
func (d *EngineDriver) coverLane(r *driverReq, lane uint8, from, to int) {
	if d.cfg.ResumeGapFromLastToken && r.resumed {
		panic(fmt.Sprintf("engine driver: %s resumed as a steady decoder", r.req.ID))
	}
	for q := from; q < to; q++ {
		if d.delta.laneOf[q] != lane {
			continue
		}
		d.decodeStep(r, d.delta.ends[q], d.steadyTokens(r, q))
	}
}

// wide reports whether any of delta batches from..to-1 ran steady drafters (a width above one).
func (dd *deltaDriver) wide(from, to int) bool {
	for _, w := range dd.widths[from:to] {
		if w > 1 {
			return true
		}
	}
	return false
}

// finishedIn reports whether res finishes request id.
func finishedIn(res engine.Result, id string) bool {
	for _, f := range res.Finished {
		if f.ID == id {
			return true
		}
	}
	return false
}

// decodeStep writes a decode step of r that emitted k tokens at endLog[cur], not its first and
// not after a preemption, as apply writes one: a one-token step joins r's run (flushRun), a step
// of more tokens is one ITL entry of its own, and under StreamInterval the client's view is
// delivered.
func (d *EngineDriver) decodeStep(r *driverReq, cur, k int) {
	end := d.endLog[cur]
	grouped := d.cfg.StreamInterval > 1
	if k == 1 && !grouped {
		if r.runLen > 0 && (r.runStart+r.runLen != cur || r.lastEnd != d.endLog[cur-1]) {
			d.flushRun(r)
		}
		if r.runLen == 0 {
			r.runStart, r.runPrev = cur, r.lastEnd
		}
		r.runLen++
	} else {
		d.flushRun(r)
		gap := end - r.lastEnd
		r.req.AppendStepGap(gap, k, !grouped)
	}
	r.resumed = false
	r.lastEnd = end
	if grouped {
		d.deliver(r, k, end, false, r.req.ITL[len(r.req.ITL)-1])
	}
	r.emitted += k
}

// stagedBatch is a pipelined runner step's sampling requests, the requests its schedule freed
// (preempted, or finished since the schedule before), and when it left the last stage.
type stagedBatch struct {
	reqs, freed map[string]bool
	end         int64
	// A delta batch states its steady decoders by count, not by name (reqs lists the others):
	// each one samples, so the runner step waits on the batch's token for as long as one of them
	// is live. steadyN is how many it ran, seq and lane name the batch (steadyMember), and
	// steadyDead the ones a schedule freed since (freeSteady).
	steadyN, seq int
	lane         uint8
	steadyDead   map[string]bool
}

// NewEngineDriver wraps an engine for the host's event loop. When the engine is Planned and its
// plan states an admission queue (plan.HostPlan.Admission), requests queue on it (INV-R1).
func NewEngineDriver(eng engine.Engine, cfg EngineDriverConfig) *EngineDriver {
	d := &EngineDriver{eng: eng, cfg: cfg, Horizon: cfg.Horizon, Metrics: NewMetrics(),
		reqs: map[string]*driverReq{}}
	if sp, ok := eng.(engine.SpeculativeDeltas); ok {
		// The driver reads a steady drafter's tokens from the outcome's rule (RFC
		// delta-engine-contract, section 5, A4): cover replays each request's carry.
		if err := sp.SetSpeculativeDeltas(true); err != nil {
			panic(fmt.Sprintf("engine driver: %v", err))
		}
	}
	if _, _, err := engine.Deltas(eng); err != nil {
		panic(fmt.Sprintf("engine driver: %v", err))
	}
	// The engine states the admission queue in its plan; an engine that states none, or one with
	// no servers, has requests wait only their delay.
	if p, ok := eng.(engine.Planned); ok {
		d.admissionPlan = p.Plan()
		if q := d.admissionPlan.Host.Admission; q.Enabled() {
			stage, err := NewAdmissionStage(q)
			if err != nil {
				panic(fmt.Sprintf("engine driver: the engine's admission queue: %v", err))
			}
			d.stage = stage
		}
	}
	d.levels = acceptanceLevels(cfg.Acceptance, cfg.AcceptanceDrafts, cfg.AcceptanceSpread)
	return d
}

// HostFacts are the host-side facts an instance's driver was built with: the plan its engine
// states (when it is Planned), the cost model that prices the host's demands, and the host's
// per-token and per-request work. A reduced evaluator reads them from here and holds no copy of
// how the driver applies them (SIM-21).
type HostFacts struct {
	Plan    plan.PoolPlan
	Planned bool
	// Environment prices the plan's admission demands (env.Environment.HostDemand); nil when the
	// driver has none.
	Environment env.Environment
	// PostDecodeFixedOverhead and OutputTokenProcessingTime are the driver's, in microseconds.
	PostDecodeFixedOverhead, OutputTokenProcessingTime int64
	// StreamInterval is the API server's stream_interval, 0 or 1 for every step.
	StreamInterval int
	// Acceptance is the mean draft acceptance rate the driver applies.
	Acceptance float64
}

// HostFacts returns the host-side facts the driver was built with.
func (d *EngineDriver) HostFacts() HostFacts {
	_, planned := d.eng.(engine.Planned)
	return HostFacts{Plan: d.admissionPlan, Planned: planned, Environment: d.cfg.Environment,
		PostDecodeFixedOverhead: d.cfg.PostDecodeFixedOverhead, OutputTokenProcessingTime: d.cfg.OutputTokenProcessingTime,
		StreamInterval: d.cfg.StreamInterval, Acceptance: d.cfg.Acceptance}
}

// Engine returns the engine the driver holds.
func (d *EngineDriver) Engine() engine.Engine { return d.eng }

// AdmissionStage is the queue requests wait in before the engine admits them (INV-R1), nil when
// the engine states none.
func (d *EngineDriver) AdmissionStage() *AdmissionStage { return d.stage }

// DriverEvent is an event of an engine-driven instance.
type DriverEvent interface {
	Timestamp() int64
	Priority() int
	run(d *EngineDriver)
}

// The driver's queue orders its events by EventQueue's (timestamp, priority, seqID), by
// wrapping each driver event in an Event shim, which the cluster loop handles as any instance
// event: a driver event runs on its driver.
type driverShim struct {
	ev DriverEvent
	d  *EngineDriver
}

func (s *driverShim) Timestamp() int64 { return s.ev.Timestamp() }
func (s *driverShim) Priority() int    { return s.ev.Priority() }
func (s *driverShim) Execute()         { s.ev.run(s.d) }

func (d *EngineDriver) schedule(ev DriverEvent) {
	d.seqCounter++
	heap.Push(&d.eventQueue, eventEntry{event: &driverShim{ev: ev, d: d}, seqID: d.seqCounter})
}

// inPipeline counts the requests whose arrival or render is still a queued event: accepted by
// the host and not yet handed to the engine, and not timed out (a timeout is its own bucket).
func (d *EngineDriver) inPipeline() int {
	n := 0
	for _, e := range d.eventQueue {
		var req *Request
		switch ev := e.event.(*driverShim).ev.(type) {
		case *driverArrivalEvent:
			req = ev.req
		case *driverQueuedEvent:
			req = ev.req
		}
		if req != nil && req.State != StateTimedOut && !d.legAborted(req.ID) {
			n++
		}
	}
	return n
}

// HasPendingEvents reports whether an event is queued.
func (d *EngineDriver) HasPendingEvents() bool { return len(d.eventQueue) > 0 }

// WakesPastHorizon reports whether the engine's next wake falls after the horizon. The driver
// does not schedule such a wake, so a run whose only remaining work waits for it drains before
// its horizon, and a host reads this to end that run at its horizon rather than as a stall
// (#2685).
func (d *EngineDriver) WakesPastHorizon() bool { return d.wakePastHorizon }

// PeekNextEventTime is the earliest queued event's time. Callers check HasPendingEvents first.
func (d *EngineDriver) PeekNextEventTime() int64 { return d.eventQueue[0].event.Timestamp() }

// ProcessNextEvent pops the earliest event, advances the clock and runs it. A superseded wake, or
// the timeout of a request that already completed, is returned without advancing the clock, as
// Simulator drops a superseded idle wake and an orphaned timeout (lazy cancellation); Skipped
// reports it.
func (d *EngineDriver) ProcessNextEvent() Event {
	entry := heap.Pop(&d.eventQueue).(eventEntry)
	shim := entry.event.(*driverShim)
	if shim.Skipped() {
		return entry.event
	}
	d.preEventClock = d.Clock
	d.Clock = shim.Timestamp()
	d.fp.events++
	shim.ev.run(d)
	d.drainPeer(d.Clock)
	return entry.event
}

// HeadIsNoop reports whether the earliest queued event is one ProcessNextEvent drops without
// running: a superseded wake, or the timeout of a request that already left the engine. Both stay
// no-ops, so a host may treat the queue as holding no work before the next event after it (#2072).
// Callers check HasPendingEvents first.
func (d *EngineDriver) HeadIsNoop() bool {
	return d.eventQueue[0].event.(*driverShim).Skipped()
}

// Skipped reports whether ev, an event ProcessNextEvent returned, was dropped without running
// (lazy cancellation), so a caller that advanced its own clock to ev's time restores it, as it
// does for the compatibility engine's dropped events.
func (s *driverShim) Skipped() bool {
	switch e := s.ev.(type) {
	case *driverWakeEvent:
		return e.cancelled
	case *driverTimeoutEvent:
		return e.dead(s.d)
	}
	return false
}

// Run runs the instance alone to its horizon or until no event remains.
func (d *EngineDriver) Run() {
	for d.HasPendingEvents() {
		if d.PeekNextEventTime() > d.Horizon {
			break
		}
		d.ProcessNextEvent()
	}
	d.Finalize()
}

// Finalize records end-of-run state. A request the host accepted that the horizon caught in the
// pipeline before the engine -- its arrival or its render still an event -- is waiting too: it is
// in the host's records and in no other INV-1 bucket.
func (d *EngineDriver) Finalize() {
	waiting, running := 0, 0
	for _, r := range d.reqs {
		d.view(r)
		d.flushRun(r)
		d.syncEmitted(r)
		if r.req.State == StateRunning {
			running++
		} else {
			waiting++
		}
	}
	waiting += d.inPipeline()
	d.Metrics.StillQueued = waiting
	d.Metrics.StillRunning = running
	if q, ok := d.eng.(interface {
		QueueSnapshots() (waiting, running []int)
	}); ok {
		// The engine's per-step queue lengths, which the cluster's head-of-line blocking
		// detector averages (the compatibility engine records them at each step).
		d.Metrics.NumWaitQRequests, d.Metrics.NumRunningBatchRequests = q.QueueSnapshots()
	}
	if k, ok := d.eng.(interface {
		KVThrashing() (rate float64, events, opportunities int64, counted bool)
	}); ok {
		// The KV store's thrash counts, which the cluster aggregates (the compatibility engine's
		// offload stores count them).
		rate, events, opportunities, counted := k.KVThrashing()
		d.Metrics.KVThrashingRate = rate
		if counted {
			d.Metrics.KVThrashEvents, d.Metrics.KVThrashOpportunities = events, opportunities
		}
	}
	if a, ok := d.eng.(interface {
		AdapterEvents() (loads, evictions map[string]int64)
	}); ok {
		// The engine's cold LoRA adapter loads and evictions (INV-L3), which the report prints
		// per adapter.
		loads, evictions := a.AdapterEvents()
		maps.Copy(d.Metrics.AdapterLoadCounts, loads)
		maps.Copy(d.Metrics.AdapterEvictionCounts, evictions)
	}
	d.Metrics.SimEndedTime = min(d.Clock, d.Horizon)
	logrus.Infof("[tick %07d] Simulation ended", d.Clock)
}

// ResidentAdapterIDs are the LoRA adapters resident on the engine, for an engine that reports
// them; nil otherwise.
func (d *EngineDriver) ResidentAdapterIDs() []string {
	if a, ok := d.eng.(interface{ ResidentAdapterIDs() []string }); ok {
		return a.ResidentAdapterIDs()
	}
	return nil
}

// AdapterCapacity returns the engine's LoRA cache capacity, or zero if unavailable.
func (d *EngineDriver) AdapterCapacity() int {
	if a, ok := d.eng.(interface{ AdapterCapacity() int }); ok {
		return a.AdapterCapacity()
	}
	return 0
}

// AdapterBatchLimit returns the maximum number of distinct adapters per batch.
// Engines that report a single capacity use it for both the cache and the batch.
func (d *EngineDriver) AdapterBatchLimit() int {
	if a, ok := d.eng.(interface{ AdapterBatchLimit() int }); ok {
		return a.AdapterBatchLimit()
	}
	return d.AdapterCapacity()
}

// AdapterPins is how many of the engine's requests pin each LoRA adapter's resident slot, for an
// engine that reports it (an AdapterPins query); nil otherwise.
func (d *EngineDriver) AdapterPins() map[string]int {
	if a, ok := d.eng.(interface{ AdapterPins() map[string]int }); ok {
		return a.AdapterPins()
	}
	return nil
}

// InjectArrival schedules a request's arrival and registers it in the report.
func (d *EngineDriver) InjectArrival(req *Request) {
	d.InjectArrivalAt(req, req.ArrivalTime)
}

// InjectArrivalAt schedules a request's arrival at eventTime, keeping its own ArrivalTime.
func (d *EngineDriver) InjectArrivalAt(req *Request, eventTime int64) {
	d.schedule(&driverArrivalEvent{at: eventTime, req: req})
	d.Metrics.Requests[req.ID] = NewRequestMetrics(req, float64(req.ArrivalTime)/1e6)
}

// driverArrivalEvent delivers a request after the host's queueing work: its render, on the
// front end's render stage when there is one (Simulator.QueuedAt's rule).
type driverArrivalEvent struct {
	at  int64
	req *Request
}

func (e *driverArrivalEvent) Timestamp() int64 { return e.at }
func (e *driverArrivalEvent) Priority() int    { return PriorityArrival }
func (e *driverArrivalEvent) run(d *EngineDriver) {
	service, serial, delay := d.hostDemand(e.req)
	at := e.at + service + serial + delay
	if d.stage != nil {
		// Only the demand on a server queues; the delay is waited out after the server is free.
		at = d.stage.AdmitSerial(e.at, service, serial) + delay
	}
	d.schedule(&driverQueuedEvent{at: at, req: e.req})
}

// hostDemand is what a request asks of the admission queue, in ticks: the time it holds a server,
// the time it then also holds the queue's serial resource, and the time it only waits. The cost
// model answers (env.Environment.HostDemand, for the plan the engine states); a driver with no
// Environment has the host's QueueingTime, all of it a delay. The three sum to the whole admission
// time, truncated once, as it always was.
func (d *EngineDriver) hostDemand(r *Request) (service, serial, delay int64) {
	if d.cfg.Environment == nil {
		if d.cfg.QueueingTime != nil {
			delay = d.cfg.QueueingTime(r)
		}
		return 0, 0, delay
	}
	var h kernel.HostDemand
	var err error
	if e, ok := d.cfg.Environment.(env.PromptDemander); ok {
		h, err = e.PromptHostDemand(d.admissionPlan, int32s(r.InputTokens), r.MessageStarts)
	} else {
		h, err = d.cfg.Environment.HostDemand(d.admissionPlan, int(r.InputLen()))
	}
	if err != nil {
		panic(fmt.Sprintf("engine driver: the admission demand of %q: %v", r.ID, err))
	}
	total := h.Total().Microseconds()
	service = min(h.Service.Microseconds(), total)
	serial = min(h.Serial.Microseconds(), total-service)
	return service, serial, total - service - serial
}

// driverQueuedEvent hands a request to the engine.
type driverQueuedEvent struct {
	at  int64
	req *Request
}

func (e *driverQueuedEvent) Timestamp() int64 { return e.at }
func (e *driverQueuedEvent) Priority() int    { return PriorityQueued }
func (e *driverQueuedEvent) run(d *EngineDriver) {
	req := e.req
	leg := d.takeLeg(req.ID)
	if leg != nil && leg.aborted {
		return
	}
	if req.State == StateTimedOut {
		return
	}
	if req.Deadline > 0 && req.Deadline <= e.at {
		req.State = StateTimedOut
		d.Metrics.TimedOutRequests++
		d.Metrics.RecordTimeout(req)
		d.done(req, e.at)
		return
	}
	if d.refused != nil {
		d.dropRefused(req, d.refused, e.at)
		return
	}
	er := d.engineRequest(req)
	// A disaggregated prefill keeps its KV for the decode side's pull (Result.Handoffs).
	er.RemoteDecode = req.RetainKVOnFinish
	leg.apply(&er)
	if err := d.addToEngine(er, e.at); err != nil {
		logrus.Warnf("dropping request %s: the engine refused it: %v", req.ID, err)
		d.Metrics.DroppedUnservable++
		d.Metrics.RecordUnserved(req, false)
		delete(d.Metrics.Requests, req.ID)
		d.done(req, e.at)
		return
	}
	// A push-model decode leg's prompt is counted where its prefill leg ran, as a pulled one's is.
	if !leg.isDecode() {
		d.Metrics.TotalInputTokens += len(req.InputTokens)
		d.Metrics.EngineAccepted++
	}
	req.State = StateQueued
	d.taken++
	dr := &driverReq{req: req, seq: d.taken, prefillLeg: leg != nil && leg.prefill, acceptance: er.Acceptance}
	if leg.isDecode() {
		dr.remote, dr.lookedUp = true, true
	}
	d.reqs[req.ID] = dr
	if req.Deadline > 0 && req.Deadline <= d.Horizon {
		dr.timeout = &driverTimeoutEvent{at: req.Deadline, req: req}
		d.schedule(dr.timeout)
	}
	d.stepAfterArrivals(e.at)
}

// KVTransferParamsTag is the engine.Request tag that carries a request's kv_transfer_params
// (the vLLM engine core/vllm TagKVTransferParams).
const KVTransferParamsTag = "kv_transfer_params"

// engineRequest is req as the engine is told it.
func (d *EngineDriver) engineRequest(req *Request) engine.Request {
	er := engine.Request{
		ID:              req.ID,
		Prompt:          int32s(req.InputTokens),
		Output:          int32s(req.OutputTokens),
		MaxOutputTokens: req.MaxOutputLen,
		ArrivalTime:     req.ArrivalTime,
		Adapter:         req.Adapter,
		Acceptance:      d.nextAcceptance(),
	}
	if d.cfg.PriorityOf != nil {
		er.Priority = d.cfg.PriorityOf(req.SLOClass)
	}
	if req.SLOClass != "" {
		// The request's SLO class, an opaque fact for an engine whose priority policy reads it.
		er.Tags = map[string]string{"slo_class": req.SLOClass}
	}
	if req.KVTransferParams != "" {
		// The request's kv_transfer_params, as the P/D gateway sets them for a p2p handoff.
		if er.Tags == nil {
			er.Tags = map[string]string{}
		}
		er.Tags[KVTransferParamsTag] = req.KVTransferParams
	}
	return er
}

// stepAfterArrivals answers an Add: it asks the engine when to wake, and, when no batch is in
// flight, queues a step at now that runs after every arrival of this instant (the contract's
// same-instant order, arrivals before steps; the compatibility engine's scheduleStepBy), so
// requests that reach the engine together share its next batch. With a batch in flight, vLLM's
// loop waits on that batch's output, and its Complete steps the engine.
func (d *EngineDriver) stepAfterArrivals(now int64) {
	if d.leader != nil {
		// A member's step is its group's, which its leader runs.
		d.kickMember(now)
		return
	}
	d.rearmWake(now)
	// The leader keeps its lockstep steps in groupInFlight, not inFlight, so a step in flight for
	// the group is gated here too: without this a leader arrival would queue a redundant step that
	// kickGroup's StepDue guard only drops. The next step is scheduled when the in-flight one ends
	// (driverGroupStepEnd re-kicks the leader).
	if len(d.inFlight) > 0 || len(d.groupInFlight) > 0 || d.stepPending {
		return
	}
	d.stepPending = true
	d.schedule(&driverArrivalStep{at: now})
}

// driverArrivalStep is the step stepAfterArrivals queued.
type driverArrivalStep struct {
	at int64
}

func (e *driverArrivalStep) Timestamp() int64 { return e.at }
func (e *driverArrivalStep) Priority() int    { return PriorityStep }
func (e *driverArrivalStep) run(d *EngineDriver) {
	d.stepPending = false
	d.kick(e.at)
}

// driverStepEnd completes the oldest in-flight batch at its step's end; for a batch already
// applied at its start (ApplyAtStepStart), it only steps the engine again.
type driverStepEnd struct {
	at      int64
	applied bool
}

func (e *driverStepEnd) Timestamp() int64 { return e.at }
func (e *driverStepEnd) Priority() int    { return PriorityStep }
func (e *driverStepEnd) run(d *EngineDriver) {
	if d.refused != nil {
		// The engine's run ended in a refusal (engineRefused); the steps it had in flight are not completed.
		return
	}
	if e.applied {
		d.kick(e.at)
		return
	}
	if len(d.inFlight) == 0 {
		panic(fmt.Sprintf("engine driver: a step ended at %d with no batch in flight", e.at))
	}
	fb := d.inFlight[0]
	d.inFlight = slices.Delete(d.inFlight, 0, 1)
	res, err := d.completeBatch(fb, d.outcome(fb), e.at)
	if err != nil {
		if d.engineRefused(err, e.at) {
			return
		}
		panic(fmt.Sprintf("engine driver: Complete(%d) at %d: %v", fb.b.ID, e.at, err))
	}
	d.apply(fb.b, res, e.at, fb.seq)
	d.kick(e.at)
}

// outcome is what executing b produced that the engine does not decide: for each request that
// verified drafts, how many the target accepted. The count is the compatibility engine's carry
// rule (commitDecodeTokens): the request accrues α x drafts each step it verifies, and is told
// the whole part, so the long-run mean is exactly α of the drafts, deterministically (INV-6).
func (d *EngineDriver) outcome(fb driverBatch) engine.Outcome {
	var out engine.Outcome
	if d.cfg.Acceptance <= 0 {
		return out
	}
	if fb.seq >= 0 {
		// A delta batch's steady drafters accept by the rule, each by its own carry, which the
		// engine and cover replay; only the listed rows are walked here (RFC
		// delta-engine-contract, section 5, A4, step 3).
		d.delta.rule.Alpha = d.cfg.Acceptance
		out.Steady = &d.delta.rule
	}
	b := fb.b
	for _, s := range b.Reqs {
		r := d.reqs[s.ID]
		if r == nil || s.Drafts <= 0 {
			continue
		}
		if fb.seq >= 0 {
			// Its steady verifies before this one take their steps of the carry first.
			d.settle(r, fb.seq)
		}
		var n int
		r.acceptCarry, n = engine.SteadyOutcome{Alpha: d.cfg.Acceptance}.For(r.acceptance).AcceptStep(r.acceptCarry, s.Drafts)
		if n > 0 {
			if out.Accepted == nil {
				out.Accepted = map[string]int{}
			}
			out.Accepted[s.ID] = n
		}
	}
	return out
}

// driverWakeEvent steps the engine at an instant it asked for.
type driverWakeEvent struct {
	at        int64
	cancelled bool
}

func (e *driverWakeEvent) Timestamp() int64 { return e.at }
func (e *driverWakeEvent) Priority() int    { return PriorityStep }
func (e *driverWakeEvent) run(d *EngineDriver) {
	if d.pendingWake == e {
		d.pendingWake = nil
	}
	d.kick(e.at)
}

// driverTimeoutEvent ends a request at its client deadline.
type driverTimeoutEvent struct {
	at  int64
	req *Request
}

func (e *driverTimeoutEvent) Timestamp() int64 { return e.at }
func (e *driverTimeoutEvent) Priority() int    { return PriorityTimeout }
func (e *driverTimeoutEvent) run(d *EngineDriver) {
	req := e.req
	if req == nil || req.State == StateTimedOut || e.dead(d) {
		return
	}
	if err := d.eng.Finish(req.ID, engine.FinishTimeout, e.at); err != nil {
		panic(fmt.Sprintf("engine driver: Finish(%s): %v", req.ID, err))
	}
	d.noteFreed(req.ID)
	d.abandonWrites(req.ID, e.at)
	req.State = StateTimedOut
	d.Metrics.TimedOutRequests++
	d.Metrics.RecordTimeout(req)
	d.dropReq(req.ID)
	d.done(req, e.at)
	d.kick(e.at)
}

// dead reports a timeout whose request already left the engine: completed, or failed by the
// engine before it emitted anything (finish).
func (e *driverTimeoutEvent) dead(d *EngineDriver) bool {
	return e.req == nil || e.req.State == StateCompleted || d.unserved[e.req.ID]
}

// dropReq removes a request from the driver's books and lets go of its pending deadline event's
// hold on it. The event stays in the queue until its time, which for a request that completed long
// before can be hours of simulated time away (aiperf's default client timeout is 6 h); a held
// *Request keeps its prompt alive for all of it, which grew a long agentic replay's memory without
// bound (inference-sim#2201).
func (d *EngineDriver) dropReq(id string) {
	if r := d.reqs[id]; r != nil {
		d.view(r)
		d.flushRun(r)
		d.syncEmitted(r)
		if r.timeout != nil {
			r.timeout.req = nil
			r.timeout = nil
		}
	}
	delete(d.reqs, id)
}

// kick schedules as many batches as the engine admits at now, each starting when the GPU is
// free, then asks the engine when to wake. Batches are scheduled only when the GPU has a free
// in-flight slot: Schedule returns ErrNoCapacity at the engine's limit.
func (d *EngineDriver) kick(now int64) {
	if d.refused != nil {
		return
	}
	if d.leader != nil {
		d.kickMember(now)
		return
	}
	if len(d.members) > 0 {
		d.kickGroup(now)
		return
	}
	for {
		b, err := d.scheduleBatch(now)
		if errors.Is(err, engine.ErrNoCapacity) {
			break
		}
		if err != nil {
			if d.engineRefused(err, now) {
				return
			}
			panic(fmt.Sprintf("engine driver: Schedule at %d: %v", now, err))
		}
		d.notePreempted(b, now)
		d.finishUnrun(b.Finished, now)
		if b.Empty() {
			d.noteEmptyStep(b)
			d.noteIdle(now)
			d.startTransfers(b.TransfersStarted, now)
			break
		}
		seq := d.issue(b, now)
		d.fp.countStep(seq >= 0)
		start, end, classes := d.timeBatchClasses(b, now, true)
		d.Metrics.Busy.Record(d.eng, b, start, end)
		d.Metrics.Classes.RecordNanos(b, classes, start, end)
		// The worker submits a step's offload copies after its forward pass, and each copy's
		// stream waits on the compute stream (startTierTransfer): they start when the step ends.
		d.startTransfersAfter(b.TransfersStarted, now, end)
		d.stepIdx++
		d.noteStep(now)
		d.admit(b, now, start)
		if d.cfg.ApplyAtStepStart {
			res, err := d.completeBatch(driverBatch{b: b, seq: seq}, d.outcome(driverBatch{b: b, seq: seq}), end)
			if err != nil {
				if d.engineRefused(err, now) {
					return
				}
				panic(fmt.Sprintf("engine driver: Complete(%d) at %d: %v", b.ID, now, err))
			}
			d.apply(b, res, end, seq)
			d.schedule(&driverStepEnd{at: end, applied: true})
			continue
		}
		d.inFlight = append(d.inFlight, driverBatch{b: b, end: end, seq: seq})
		d.schedule(&driverStepEnd{at: end})
	}
	d.rearmWake(now)
}

// timeBatch is when a batch scheduled at now starts and ends. On one device it starts when the
// one before it ends. Through an engine that splits its steps by pipeline stage
// (engine.Pipelined, vLLM at pipeline_parallel_size > 1), each stage is its own device: stage s
// of the batch starts once the batch has left stage s-1 and stage s has finished the batch
// ahead of it, and the batch ends when its last stage does -- the overlap vLLM's batch queue
// keeps max_concurrent_batches batches in flight for (batch_queue_size, step_with_batch_queue,
// vllm/v1/engine/core.py:235-241, 774-903@3b3ffc97).
// The contract is blis-schemas engine.Pipelined; its stages sum to StepTime.
func (d *EngineDriver) timeBatch(b engine.Batch, now int64) (start, end int64) {
	start, end, _ = d.timeBatchClasses(b, now, false)
	return start, end
}

// timeBatchClasses is timeBatch that, when withClasses is set, also returns the step's class times from the estimate that priced it (engine.ClassPriced), so the cost model prices the step
// once; nil for an engine that states none.
func (d *EngineDriver) timeBatchClasses(b engine.Batch, now int64, withClasses bool) (start, end int64, classes map[string]int64) {
	start = max(now, d.gpuFreeAt)
	var endFence int64
	if f, ok := d.eng.(engine.Fenced); ok {
		var startFence int64
		startFence, endFence = f.Fences(b)
		start = max(start, startFence)
	}
	var total int64
	switch cp, priced := d.eng.(engine.ClassPriced); {
	case withClasses && priced:
		total, classes = cp.StepTimeClasses(b)
		total = max(total, 1)
	case withClasses:
		total = max(d.eng.StepTime(b), 1)
		if ct, ok := d.eng.(engine.ClassTimed); ok {
			classes = ct.StepClassNanos(b)
		}
	default:
		total = max(d.eng.StepTime(b), 1)
	}
	if h, ok := d.eng.(engine.HostLed); ok {
		total -= d.hostAhead(h, b, now, start, total, classes)
	}
	total = max(total, endFence-start)
	p, ok := d.eng.(engine.Pipelined)
	if !ok {
		d.gpuFreeAt = start + total
		return start, d.gpuFreeAt, classes
	}
	stages := p.StageTimes(b)
	if len(stages) <= 1 && d.stageFreeAt == nil {
		d.gpuFreeAt = start + total
		return start, d.gpuFreeAt, classes
	}
	if len(stages) <= 1 {
		// A batch the engine did not split, behind pipelined ones, holds every stage: it starts
		// when the first frees and ends no earlier than the pipeline drains, since batches
		// complete in the order they were scheduled (the step end completes inFlight[0]).
		start = max(now, d.stageFreeAt[0])
		end = max(start+total, d.pipelineDrainsAt)
		for i := range d.stageFreeAt {
			d.stageFreeAt[i] = end
		}
		d.gpuFreeAt, d.pipelineDrainsAt = end, end
		d.noteStaged(b, end, len(d.stageFreeAt))
		return start, end, classes
	}
	if len(d.stageFreeAt) != len(stages) {
		d.stageFreeAt = make([]int64, len(stages))
	}
	start = max(now, d.stageFreeAt[0])
	// vLLM's V2 runner holds a non-last pipeline rank's step T until step T-pp's sampled tokens
	// are broadcast (update_pp_decode_requests before the forward, model_runner.py:1304-1310,
	// 1883@3b3ffc97; PPHandler.get_prev_sampled_outputs' wait_event on the slot pp steps back,
	// pp_utils.py:323-347@3b3ffc97). The wait is on the step, not on a shared request: it is
	// skipped only when that step sampled for no request still live, its requests all non-final
	// prefill chunks (compute_need_sampled_mask, gpu/pp_utils.py:43-57@3b3ffc97) or freed since (a preempted
	// request's slot is freed by finish_requests, model_runner.py:1283-1297@3b3ffc97). So the first stage of
	// this batch waits for the batch pp steps back to leave the last stage when it sampled for a
	// request not preempted since. The async scheduler's own stagger (a decode is eligible again
	// only pp steps later, async_scheduler.py:53-55@3b3ffc97) is the engine's.
	pp := len(stages)
	start = max(start, d.ppWait(pp), d.emptyWait)
	d.emptyWait = 0
	at := start
	for i, st := range stages {
		at = max(at, d.stageFreeAt[i]) + max(st, 1)
		d.stageFreeAt[i] = at
	}
	// The next batch may enter as soon as the first stage frees; BusyUntil reports when the
	// whole pipeline drains.
	d.gpuFreeAt = d.stageFreeAt[0]
	d.pipelineDrainsAt = at
	d.noteStaged(b, at, pp)
	return start, at, classes
}

// hostAhead is the part of b's price that the host does while the batch before b still runs, and takes it off the uncovered host time
// of classes. The host turns to b at now, or once it has launched the batch before it (hostFreeAt), and the device to b at start.
func (d *EngineDriver) hostAhead(h engine.HostLed, b engine.Batch, now, start, total int64, classes map[string]int64) int64 {
	from := max(now, d.hostFreeAt)
	ahead, issued := h.HostIssue(b)
	d.hostFreeAt = from + issued
	hidden := min(ahead, start-from, total-1)
	if hidden <= 0 {
		return 0
	}
	if _, ok := classes[string(kernel.ClassUncoveredHost)]; ok {
		classes[string(kernel.ClassUncoveredHost)] -= hidden * int64(time.Microsecond)
	}
	return hidden
}

// ppWait is when the runner step pp back leaves the last stage, if the step about to run waits on
// it: it sampled for a request no step since has freed; 0 otherwise.
func (d *EngineDriver) ppWait(pp int) int64 {
	n := len(d.recentStages)
	if n < pp {
		return 0
	}
	prev := d.recentStages[n-pp]
	for id := range prev.reqs {
		if !d.preemptedSince(id, n-pp) {
			return prev.end
		}
	}
	if prev.steadyN > len(prev.steadyDead) {
		return prev.end
	}
	return 0
}

// freeSteady records that request id is freed (preempted, or finished since the schedule before):
// every runner step of the last pp that ran it as a steady decoder no longer waits on its token.
func (d *EngineDriver) freeSteady(id string) {
	r := d.reqs[id]
	if r == nil {
		return
	}
	for i := range d.recentStages {
		sb := &d.recentStages[i]
		if sb.steadyN == 0 || sb.steadyDead[id] || !d.steadyMember(r, sb.seq, sb.lane) {
			continue
		}
		if sb.steadyDead == nil {
			sb.steadyDead = map[string]bool{}
		}
		sb.steadyDead[id] = true
	}
}

// noteStaged records a runner step scheduled through the pipeline and when it leaves the last
// stage, keeping the last pp (timeBatch's T-pp dependency): the requests it sampled for and those
// its schedule freed. A request samples when its step reaches the end of its prefill, computed +
// scheduled >= prefill_len, and is not a final prefill chunk whose one token reaches its length
// cap (compute_need_sampled_mask, pp_utils.py:42-56@3b3ffc97). prefill_len is the prompt plus the
// outputs before the request's admission, so a resumed request's recompute samples only at its
// end (states.py:104-110@3b3ffc97); the cap is max_tokens, 1 for a disaggregated prefill.
func (d *EngineDriver) noteStaged(b engine.Batch, end int64, pp int) {
	if rs, ok := d.eng.(runnerStepper); ok {
		d.runnerSteps = rs.RunnerSteps()
	}
	ids := map[string]bool{}
	for _, s := range b.Reqs {
		prefillLen, maxTokens := s.PromptLen, 0
		if r := d.reqs[s.ID]; r != nil {
			if r.req.State != StateRunning || r.prefillLen == 0 {
				// Admitted by this schedule: the runner adds it with every token so far
				// (add_requests, model_runner.py:1312-1328@3b3ffc97).
				r.prefillLen = s.PromptLen + r.emitted
			}
			prefillLen, maxTokens = r.prefillLen, r.req.MaxOutputLen
			if r.req.RetainKVOnFinish {
				maxTokens = 1
			}
		}
		prefilling := s.Computed < prefillLen
		capped := maxTokens > 0 && prefilling && prefillLen+1 >= s.PromptLen+maxTokens
		if s.Computed+s.Tokens >= prefillLen && !capped {
			ids[s.ID] = true
		}
	}
	sb := stagedBatch{reqs: ids, end: end}
	if b.Steady != nil && b.Steady.Count > 0 {
		sb.steadyN, sb.seq, sb.lane = b.Steady.Count, d.delta.issued-1, uint8(b.Steady.Lane)
	}
	d.pushStage(sb, b.Preempted, pp)
}

// pushStage appends one runner step, with the requests its schedule preempted and those finished
// since the schedule before, keeping the last pp.
func (d *EngineDriver) pushStage(sb stagedBatch, preempted []string, pp int) {
	for _, id := range preempted {
		d.freeSteady(id)
	}
	if len(preempted) > 0 || len(d.freedPending) > 0 {
		sb.freed = d.freedPending
		if sb.freed == nil {
			sb.freed = make(map[string]bool, len(preempted))
		}
		for _, id := range preempted {
			sb.freed[id] = true
		}
		d.freedPending = nil
	}
	d.recentStages = append(d.recentStages, sb)
	if len(d.recentStages) > pp {
		d.recentStages = d.recentStages[len(d.recentStages)-pp:]
	}
}

// runnerStepper is an engine that counts its runner steps: the vLLM engine core/vllm's RunnerSteps, the
// execute_model calls it has made, one per schedule, including those that ran no tokens. It is
// optional, outside blis-schemas' contract; without it the driver counts the batches it times.
type runnerStepper interface{ RunnerSteps() int }

// noteEmptyStep records a schedule that ran nothing as a pipelined runner step when the engine
// counts one. vLLM's execute_model still pops the slot pp steps back, waits on it and reserves an
// empty one before it returns early (update_pp_decode_requests, model_runner.py:1880-1903@3b3ffc97;
// pp_utils.py:323-347@3b3ffc97; no sample_tokens follows, core.py:811-813@3b3ffc97), so the step pp after
// it waits on nothing, and its wait_event holds the main stream for the next forward.
func (d *EngineDriver) noteEmptyStep(b engine.Batch) {
	rs, ok := d.eng.(runnerStepper)
	if !ok {
		return
	}
	n := rs.RunnerSteps()
	if pp := len(d.stageFreeAt); pp > 0 {
		for range n - d.runnerSteps {
			d.emptyWait = max(d.emptyWait, d.ppWait(pp))
			d.pushStage(stagedBatch{}, b.Preempted, pp)
			b.Preempted = nil
		}
	}
	d.runnerSteps = n
}

// noteFreed records a request the engine finished: the next schedule's finished_req_ids frees its
// runner state (model_runner.py:1283-1297@3b3ffc97), so a later step no longer waits on its token.
func (d *EngineDriver) noteFreed(id string) {
	if d.stageFreeAt == nil {
		return
	}
	d.freeSteady(id)
	if d.freedPending == nil {
		d.freedPending = map[string]bool{}
	}
	d.freedPending[id] = true
}

// preemptedSince reports whether a schedule after recentStages[i] freed request id (preempted or
// finished it), which frees its runner state, so recentStages[i]'s token for it no longer gates a
// step.
func (d *EngineDriver) preemptedSince(id string, i int) bool {
	for _, sb := range d.recentStages[i+1:] {
		if sb.freed[id] {
			return true
		}
	}
	return false
}

// admit records a batch scheduled at now whose step starts at start: each request's first
// scheduling (its state, scheduling delay and admission prefix lookup), at the current step index.
func (d *EngineDriver) admit(b engine.Batch, now, start int64) {
	for _, s := range b.Reqs {
		if r := d.reqs[s.ID]; r != nil && r.req.State != StateRunning {
			d.view(r)
			if r.remote && r.emitted == 0 {
				// A remote-prefilled request's first token is a decode step's: its gap runs
				// from the step's start.
				r.lastEnd = start
			}
			r.req.State = StateRunning
			if d.OnRunState != nil {
				d.OnRunState(r.req, true)
			}
			r.scheduledIdx = d.stepIdx
			var lookup PrefixLookup
			if s.PrefixLookup && !r.lookedUp {
				// The first admission's prefix-cache lookup, as the engine reports it
				// (Scheduled.PrefixLookup). Engines with a connector report their own split.
				// Without one, the scheduled cache hit is entirely local. The report's
				// hit rate is vLLM's prefix-cache stat over first admissions: a preempted
				// request's lookup again is not counted (PrefixCacheStats.record,
				// vllm/v1/metrics/stats.py:139-156@3b3ffc97).
				r.lookedUp = true
				hits := metrics.CacheHits{Device: int64(s.CachedTokens)}
				if o, ok := d.eng.(interface {
					CachedTokensBySource(string) metrics.CacheHits
				}); ok {
					hits = o.CachedTokensBySource(s.ID)
				}
				lookup = PrefixLookup{QueryTokens: r.req.InputLen(), Hits: hits}
			}
			d.Metrics.RecordScheduled(r.req, now, lookup)
		}
	}
}

// notePreempted counts each request the step at now preempted, and records now as the time
// of that preemption against the request (Metrics.RequestPreemptions).
func (d *EngineDriver) notePreempted(b engine.Batch, now int64) {
	for _, id := range b.Preempted {
		d.Metrics.PreemptionCount++
		d.Metrics.RequestPreemptions[id] = append(d.Metrics.RequestPreemptions[id], now)
		if r := d.reqs[id]; r != nil {
			d.view(r)
			r.req.State = StateQueued
			if d.OnRunState != nil {
				d.OnRunState(r.req, false)
			}
			r.resumed = r.emitted > 0
		}
	}
}

// rearmWake follows the contract's wake protocol: an earlier instant than the pending wake
// supersedes it, a later one or none replaces it, and a wake already due at now is left alone.
// The guard reads at <= now: events run in time order, so a pending wake before now does not
// arise, and the < side only keeps such a wake rather than lose it.
func (d *EngineDriver) rearmWake(now int64) {
	at, ok := d.eng.NextWake(now)
	d.wakePastHorizon = ok && at > d.Horizon
	if d.pendingWake != nil {
		// A wake already due at this instant has not run yet: a call at the same instant reached
		// rearmWake first, because a cluster event runs before the instance's own events at a tick
		// (BC-4) — AddRemote starting a handoff's pull, say. It will fire this instant and step the
		// engine, which re-arms the next wake, so leave it: NextWake reports only wakes strictly
		// after now (the engine's idle wake is now the current instant, no longer > now), so
		// cancelling the due one here would strand the step it stands for and the run would stall
		// with work outstanding and no event to move it (#2788, SIM-7).
		if d.pendingWake.at <= now {
			return
		}
		if ok && at == d.pendingWake.at {
			return
		}
		d.pendingWake.cancelled = true
		d.pendingWake = nil
	}
	if !ok || at > d.Horizon {
		return
	}
	w := &driverWakeEvent{at: at}
	d.pendingWake = w
	d.schedule(w)
}

// apply records what a completed batch made visible: first tokens, inter-token latencies and
// finishes, in the host's report terms.
func (d *EngineDriver) apply(b engine.Batch, res engine.Result, end int64, seq int) {
	d.noteHandoffs(res.Handoffs)
	if d.kvEventSink != nil && len(res.KVEvents) > 0 {
		events := make([]KVEvent, len(res.KVEvents))
		for i, e := range res.KVEvents {
			events[i] = KVEvent{Removed: e.Removed, Hash: e.Hash, Parent: e.Parent, Tokens: tokenIDs(e.Tokens), Tier: e.Tier,
				Cleared: e.Cleared, LoRAID: e.LoRAID, LoRAName: e.LoRAName, ExtraKeys: e.ExtraKeys,
				CacheSalt: e.CacheSalt, GroupIdx: e.GroupIdx, SpecKind: e.SpecKind, SlidingWindow: e.SlidingWindow}
		}
		d.kvEventSink(end, events)
	}
	d.endLog = append(d.endLog, end)
	cur := len(d.endLog) - 1
	if seq >= 0 {
		d.applySteady(b, res, seq, cur)
	}
	// The ids of the step's first tokens; most steps have none, and a nil map reads as empty.
	var firsts map[string]bool
	if len(res.FirstTokens) > 0 {
		firsts = make(map[string]bool, len(res.FirstTokens))
		for _, id := range res.FirstTokens {
			firsts[id] = true
		}
	}
	ids := res.EmittedOrder
	if !emittedOrderNames(ids, res.Emitted) {
		ids = make([]string, 0, len(res.Emitted))
		for id := range res.Emitted {
			ids = append(ids, id)
		}
		sort.Strings(ids)
	}
	place := d.handedPlaces(b, res, firsts)
	for _, id := range ids {
		r := d.reqs[id]
		if r == nil {
			continue
		}
		emittedNow := res.Emitted[id]
		n := emittedNow
		grouped := d.cfg.StreamInterval > 1
		firstStep := false
		if n > 0 {
			d.noteProgress()
		}
		if firsts[id] && (r.emitted == 0 || r.remote && !r.req.TTFTSet) {
			// A remote-prefilled request's decode steps emit before any first token; preempted, it
			// prefills again here, and that prefill's token is its first, as the compatibility
			// engine stamps it.
			r.resumed = false
			handed := place[id]
			r.req.FirstTokenWait = d.handedOnAt(end, handed) - d.handedOnAt(end, 1)
			r.req.FirstTokenTime = d.handedOnAt(end, handed) - r.req.ArrivalTime
			r.req.TTFTSet = true
			d.Metrics.RequestTTFTs[id] = float64(r.req.FirstTokenTime)
			if d.OnFirstToken != nil {
				d.OnFirstToken(r.req, r.req.ArrivalTime+r.req.FirstTokenTime)
			}
			r.lastEnd = end
			n-- // the first token's latency is TTFT, not an ITL entry
			firstStep = true
		}
		if n == 1 && !grouped && !firstStep && (!d.cfg.ResumeGapFromLastToken || !r.resumed) {
			// A one-token decode step: its gap, end - lastEnd, joins
			// the request's pending run when the run's last step is the one before this and set
			// lastEnd; flushRun writes the run's entries as the branch below would have.
			if r.runLen > 0 && (r.runStart+r.runLen != cur || r.lastEnd != d.endLog[cur-1]) {
				d.flushRun(r)
			}
			if r.runLen == 0 {
				r.runStart, r.runPrev = cur, r.lastEnd
			}
			r.runLen++
			r.resumed = false
			r.lastEnd = end
		} else if n > 0 {
			d.flushRun(r)
			// A step emitting n tokens is one ITL entry: the step's advance since the request's last
			// emitting step. The output processor works beside the engine, so it hands on a request's
			// tokens the same time after each step: that time is in TTFT, and in no gap between tokens.
			gap := end - r.lastEnd
			if d.cfg.ResumeGapFromLastToken && r.resumed {
				// A resumed prefill's sampled token: its gap runs from the last token emitted
				// before the preemption.
				var gaps int64
				for _, v := range r.req.ITL {
					gaps += v
				}
				gap = max(d.handedOnAt(end, 1)-(r.req.ArrivalTime+r.req.FirstTokenTime-r.req.FirstTokenWait+gaps), 0)
			}
			r.resumed = false
			// Without grouping each emitting step is one chunk of the step's tokens.
			r.req.AppendStepGap(gap, n, !grouped && !firstStep)
			r.lastEnd = end
		}
		if !grouped && firstStep {
			// The first chunk is the step's tokens, the first output and whatever else it emitted.
			r.req.ClientFirstTokens = emittedNow
		}
		if grouped {
			stepGap := int64(0)
			if n > 0 {
				stepGap = r.req.ITL[len(r.req.ITL)-1]
			}
			d.deliver(r, emittedNow, end, firstStep, stepGap)
		}
		r.emitted += emittedNow
	}
	for _, f := range res.Finished {
		d.noteProgress()
		d.noteFreed(f.ID)
		r := d.reqs[f.ID]
		if r == nil {
			continue
		}
		d.flushUndelivered(r, f, end)
		d.finish(r, f, end)
	}
}

// streamThreads is the threads a token passes one at a time on its way to the client: the event loop of the engine's API
// server, which sends a step's tokens request by request in the order the engine lists them, and the client's, which reads them.
const streamThreads = 2

// streamedBeside is the requests past their first token whose tokens of the step are handed on before the step's first ones:
// an engine lists the requests it runs in the order they started, and one that sends every StreamInterval tokens has that
// share of them to send.
func (d *EngineDriver) streamedBeside(b engine.Batch, res engine.Result) int64 {
	if len(res.FirstTokens) == 0 || d.cfg.OutputTokenProcessingTime == 0 {
		return 0
	}
	n := len(res.Emitted) - len(res.FirstTokens)
	if b.Steady != nil {
		n += b.Steady.Count
		if res.Steady != nil {
			n -= len(res.Steady.Except)
		}
	}
	return int64(max(n, 0) / max(d.cfg.StreamInterval, 1))
}

// handedPlaces is the place of each of the step's first tokens among the tokens it hands on: after the running requests'
// (streamedBeside), in the order the requests started and, among those that started together, reached the engine.
func (d *EngineDriver) handedPlaces(b engine.Batch, res engine.Result, firsts map[string]bool) map[string]int64 {
	if len(firsts) == 0 {
		return nil
	}
	rs := make([]*driverReq, 0, len(firsts))
	for id := range firsts {
		if r := d.reqs[id]; r != nil && (r.emitted == 0 || r.remote && !r.req.TTFTSet) {
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(x, y *driverReq) int {
		return cmp.Or(cmp.Compare(x.scheduledIdx, y.scheduledIdx), cmp.Compare(x.seq, y.seq))
	})
	before, place := d.streamedBeside(b, res), make(map[string]int64, len(rs))
	for i, r := range rs {
		place[r.req.ID] = before + int64(i) + 1
	}
	return place
}

// handedOnAt is when the client has read the nth token of a step that ended at end.
func (d *EngineDriver) handedOnAt(end, nth int64) int64 {
	return end + streamThreads*nth*d.cfg.OutputTokenProcessingTime
}

// flushRun writes r's pending run of one-token decode steps to its ITL, ClientITL and
// ClientChunk lists: each step's gap from the step before (the run's first from runPrev), a chunk
// of one token.
func (d *EngineDriver) flushRun(r *driverReq) {
	if r.runLen == 0 {
		return
	}
	req := r.req
	prev := r.runPrev
	for _, e := range d.endLog[r.runStart : r.runStart+r.runLen] {
		req.AppendStepGap(e-prev, 1, true)
		prev = e
	}
	r.runLen = 0
}

// syncEmitted writes the tokens r has emitted to its Metrics.Requests entry, the count the
// Result's request rows state for a request the run did not complete.
func (d *EngineDriver) syncEmitted(r *driverReq) {
	if r.emitted == r.synced {
		return
	}
	r.synced = r.emitted
	if rm, ok := d.Metrics.Requests[r.req.ID]; ok {
		rm.emittedTokens = r.emitted
		d.Metrics.Requests[r.req.ID] = rm
	}
}

// itlCap is the capacity a request's per-step latency lists start with: one entry a later
// output token, the most a request emitting one token a step records.
func itlCap(r *Request) int {
	return min(max(len(r.OutputTokens)-1, 1), 1<<16)
}

// deliver is the client's view of a request's tokens under StreamInterval (vLLM's output
// processor, output_processor.py:406-425@3b3ffc97): the first output is sent at once, then a
// group each time StreamInterval tokens have accumulated since the last send, and the finish
// sends what is left (flushUndelivered). Each send after the first is one entry of the request's
// ClientITL, the gap since the previous send, with its
// token count in ClientChunk. The engine's own per-step ITL entries are not touched: the engine
// schedules and samples as without it. stepGap is the step's own ITL entry, the gap of a first
// send that is not this request's first output (the decode half of a disaggregated request).
func (d *EngineDriver) deliver(r *driverReq, emittedNow int, end int64, firstStep bool, stepGap int64) {
	total := r.emitted + emittedNow
	if firstStep {
		r.sent, r.clientEnd = total, end
		r.req.ClientFirstTokens = total
		return
	}
	if emittedNow == 0 {
		return
	}
	if r.sent == 0 {
		// The first send of a request whose first output is another engine's.
		r.req.AppendChunk(stepGap, total)
		r.sent, r.clientEnd = total, end
		return
	}
	if d.cfg.StreamExact {
		if (total-1)/d.cfg.StreamInterval == (r.emitted-1)/d.cfg.StreamInterval {
			return
		}
		if emittedNow > 1 {
			if r.exact == nil {
				r.exact = NewStream(0, StreamName{Component: "delivery", Purpose: "stream_exact", Entity: r.req.ID})
			}
			if r.exact.Intn(emittedNow) != 0 {
				return
			}
		}
	} else if total-r.sent < d.cfg.StreamInterval {
		return
	}
	m := total - r.sent
	r.req.AppendChunk(end-r.clientEnd, m)
	r.sent, r.clientEnd = total, end
}

// flushUndelivered sends the client the tokens a finishing request still holds under
// StreamInterval: those emitted and not yet delivered, including the finishing step's own
// (output_processor.py:413-418@3b3ffc97).
func (d *EngineDriver) flushUndelivered(r *driverReq, f engine.Finished, end int64) {
	d.flushRun(r)
	if d.cfg.StreamInterval <= 1 || f.Reason == engine.FinishError || r.sent >= r.emitted || !r.req.TTFTSet {
		return
	}
	m := r.emitted - r.sent
	r.req.AppendChunk(end-r.clientEnd, m)
	r.sent, r.clientEnd = r.emitted, end
}

// stallLimit is the progress watchdog's limit (EngineDriverConfig.StallSteps), for each of its counts.
func (d *EngineDriver) stallLimit() int {
	if d.cfg.StallSteps <= 0 {
		return DefaultStallSteps
	}
	return d.cfg.StallSteps
}

// noteStep counts a step that ran requests toward the progress watchdog (SIM-7). It ran a forward
// pass, so it ends a run of idle schedules (noteIdle).
func (d *EngineDriver) noteStep(now int64) {
	d.stalledSteps++
	d.idleSteps = 0
	if d.stalledSteps > d.stallLimit() && d.stallErr == nil {
		d.stallErr = fmt.Errorf("%w: %d engine steps in a row, to %d µs, emitted no token and finished no request while %d request(s) waited",
			ErrNoProgress, d.stalledSteps-1, now, len(d.reqs))
	}
}

// noteIdle counts a schedule that ran no forward pass (a dummy-only or empty batch) toward the
// progress watchdog (SIM-7, inference-sim#2927). Such schedules continue only while the engine asks
// to be stepped again (NextWake), so the count passes the limit only when an engine polls for ever
// with nothing new to act on: legitimate idle polling ends in a forward pass, a token, a finish, a
// transfer landing or a new request, each of which resets it.
func (d *EngineDriver) noteIdle(now int64) {
	d.idleSteps++
	if d.idleSteps > d.stallLimit() && d.stallErr == nil {
		// A group's leader counts for the group, so it names what every rank's driver holds.
		held, by := len(d.reqs), "the driver"
		if len(d.members) > 0 {
			by = "the group's drivers"
			for _, m := range d.members {
				held += len(m.reqs)
			}
		}
		d.stallErr = fmt.Errorf("%w: %d schedules in a row, to %d µs, ran no forward pass while the engine still asked to be stepped; %d request(s) held by %s",
			ErrNoProgress, d.idleSteps-1, now, held, by)
	}
}

// resetIdle ends a run of idle schedules (noteIdle): the engine has something new to act on. A
// group member's news is the group's, whose leader counts its idle steps (kickGroup).
func (d *EngineDriver) resetIdle() {
	d.idleSteps = 0
	if d.leader != nil {
		d.leader.idleSteps = 0
	}
}

// noteProgress resets the progress watchdog: a request emitted a token or finished.
func (d *EngineDriver) noteProgress() { d.stalledSteps, d.idleSteps = 0, 0 }

// addToEngine adds er to the engine at now. A new request is something new for an engine to act on,
// so it ends a run of idle schedules (noteIdle), when the engine takes it.
func (d *EngineDriver) addToEngine(er engine.Request, now int64) error {
	if err := d.eng.Add(er, now); err != nil {
		// A refused Add leaves no trace in the engine (engine.Engine.Add), so it is no news either.
		return err
	}
	d.resetIdle()
	return nil
}

// transferLanded tells the engine that transfer id landed at now: a tier copy, a pull, a peer
// WRITE or a released handoff hold. A landing is something new for an engine to act on, so it ends
// a run of idle schedules (noteIdle).
func (d *EngineDriver) transferLanded(id engine.TransferID, now int64) error {
	d.resetIdle()
	return d.eng.TransferDone(id, true, now)
}

// StallErr is the progress watchdog's error, nil while the engine makes progress (SIM-7). The
// host checks it after each event and fails the run on it.
func (d *EngineDriver) StallErr() error { return d.stallErr }

// finishUnrun ends the requests a scheduling decision finished without running them
// (engine.Batch.Finished, blis-schemas 45f1d4e), at now: vLLM's update_from_output of a step that
// ran nothing finishes a failed KV load under kv_load_failure_policy "fail" as FINISHED_ERROR
// (vllm/v1/core/sched/scheduler.py:2894-2917@3b3ffc97). Such a request never appears in a Result,
// so without this it would stay on the driver's books, never done. An ID the driver does not hold
// is skipped, as apply skips one: a decode handoff whose pull the host failed (FailRemote) left
// the books when the cluster dropped it.
func (d *EngineDriver) finishUnrun(fs []engine.Finished, now int64) {
	for _, f := range fs {
		if r := d.reqs[f.ID]; r != nil {
			d.finish(r, f, now)
		}
	}
}

// finish ends a request the engine finished at end. One the engine failed before it emitted
// anything (engine.FinishError: vLLM answers it with an error, no token, vllm/v1/engine/
// __init__.py:85-86@3b3ffc97) is unservable, as a request the engine refuses at Add is: it is
// dropped, not completed, so it adds no latency sample. Any other finish is a completion.
func (d *EngineDriver) finish(r *driverReq, f engine.Finished, end int64) {
	d.view(r)
	d.flushRun(r)
	d.syncEmitted(r)
	if f.Reason != engine.FinishError || r.emitted > 0 {
		d.complete(r, f, end)
		return
	}
	req := r.req
	d.Metrics.DroppedUnservable++
	d.Metrics.RecordUnserved(req, false)
	delete(d.Metrics.Requests, req.ID)
	d.dropReq(req.ID)
	if d.unserved == nil {
		d.unserved = map[string]bool{}
	}
	// Its deadline, if one is pending, no longer applies (driverTimeoutEvent).
	d.unserved[req.ID] = true
	// A drop reaches the done callback as StateQueued, as a request the engine refuses at Add
	// does: SessionManager.OnComplete cancels the session on it (BC-17) and the cluster reports
	// it DoneDropped. A request the engine had admitted is StateRunning here, which both would
	// read as a completion, so a session would go on to its next round.
	req.State = StateQueued
	d.done(req, end)
}

// complete records a finished request as the compatibility engine's recordRequestCompletion
// does, with the engine's own output count.
func (d *EngineDriver) complete(r *driverReq, f engine.Finished, end int64) {
	req := r.req
	req.State = StateCompleted
	req.DepartureTime = end
	req.GeneratedTokens = f.OutputTokens
	// The computed-token count the host's session manager reads for the output a turn actually
	// produced (ProgressIndex - InputLen), as the compatibility engine leaves it: the prompt plus
	// every sampled token but the last, which is never fed back.
	req.ProgressIndex = req.InputLen() + int64(max(f.OutputTokens-1, 0))
	// A push-model prefill leg ends by length (FINISH_LENGTH(0)) when its transfer is done; it is not a
	// client response capped at a budget, so it is not a length cap of the run.
	if f.Reason == engine.FinishLength && !r.prefillLeg {
		req.LengthCapped = true
		d.Metrics.RecordLengthCapped(req)
	}
	var itlSum int64
	for _, v := range req.ITL {
		itlSum += v
	}
	var overhead int64
	if len(req.OutputTokens) > 0 {
		overhead = d.cfg.PostDecodeFixedOverhead
	}
	e2e := req.LastTokenTime() + overhead
	var itl float64
	if f.OutputTokens > 0 {
		itl = float64(itlSum) / float64(max(f.OutputTokens-1, 1))
	}
	// The completion is ordered by the clock it is processed at (Completion.Clock): the step's end,
	// or its start for a batch applied at its start, as the compatibility engine's host loop
	// processes it.
	clock := end
	if d.cfg.ApplyAtStepStart {
		clock = d.Clock
	}
	d.Metrics.RecordCompletion(Completion{
		Req: req, TTFT: req.FirstTokenTime, OutputTokens: f.OutputTokens, E2E: e2e, ITL: itl,
		Steps: d.stepIdx - r.scheduledIdx, Clock: clock, Overhead: overhead,
	})
	d.dropReq(req.ID)
	d.done(req, end)
}

func (d *EngineDriver) done(req *Request, at int64) {
	if d.OnRequestDone != nil {
		for _, next := range d.OnRequestDone(req, at) {
			d.InjectArrival(next)
		}
	}
}

// Evict ends a request the gateway evicts in flight, waiting or running, at now: the engine frees
// it (Finish with FinishAbort), and it leaves the instance's books without a completion, as a
// gateway-evicted request does on the compatibility path (counted by the cluster). It reports
// whether the instance held req.
func (d *EngineDriver) Evict(req *Request, now int64) bool {
	defer d.drainPeer(now)
	r := d.reqs[req.ID]
	if r == nil || req.State == StateCompleted || req.State == StateTimedOut {
		return false
	}
	if err := d.eng.Finish(req.ID, engine.FinishAbort, now); err != nil {
		panic(fmt.Sprintf("engine driver: Finish(%s, abort): %v", req.ID, err))
	}
	d.noteFreed(req.ID)
	d.abandonWrites(req.ID, now)
	req.State = StateCompleted
	d.dropReq(req.ID)
	d.kick(now)
	return true
}

// DrainWaiting removes the requests waiting in the engine's queue that it has not started (never
// scheduled, or preempted before emitting a token), except those keep names (nil keeps none), in
// queue order (arrival time, then request ID; R2), for a drained instance whose cluster re-routes
// them: the engine ends each (Finish, abort), which frees what it holds, and it leaves the
// instance's books without a completion or a drop. Its per-request records here (its request
// record and its scheduling delay) go with it, so the instance it is routed to records them
// alone; its own fields (ArrivalTime) are kept. The instance's counters keep what happened on it
// (its admission, prefix-cache lookups and preemptions). A request that has emitted a token, a
// decode leg whose prompt a peer computed, and the prefill leg of a push pair stay: they finish
// where they are.
func (d *EngineDriver) DrainWaiting(now int64, keep func(*Request) bool) []*Request {
	defer d.drainPeer(now)
	drained := make([]*driverReq, 0, len(d.reqs))
	for _, r := range d.reqs {
		d.view(r)
		if r.req.State == StateQueued && r.emitted == 0 && !r.resumed && !r.remote && !r.prefillLeg &&
			(keep == nil || !keep(r.req)) {
			drained = append(drained, r)
		}
	}
	sort.Slice(drained, func(i, j int) bool { // queue order: arrival, then ID for a tie (R2)
		a, b := drained[i].req, drained[j].req
		if a.ArrivalTime != b.ArrivalTime {
			return a.ArrivalTime < b.ArrivalTime
		}
		return a.ID < b.ID
	})
	out := make([]*Request, len(drained))
	for i, r := range drained {
		out[i] = r.req
	}
	for _, req := range out {
		id := req.ID
		if err := d.eng.Finish(id, engine.FinishAbort, now); err != nil {
			panic(fmt.Sprintf("engine driver: Finish(%s, abort) to drain it: %v", id, err))
		}
		d.noteFreed(id)
		d.abandonWrites(id, now)
		d.dropReq(id)
		delete(d.Metrics.Requests, id)
		delete(d.Metrics.RequestSchedulingDelays, id)
	}
	if len(out) > 0 {
		d.kick(now)
	}
	return out
}

// SetKVEventSink makes the engine publish its prefix-cache changes to sink, each batch's at the
// instant its step ends, as the router's precise-prefix producer ingests them. The engine must be
// able to publish them (an EnableKVEvents method); otherwise it is refused, naming it.
func (d *EngineDriver) SetKVEventSink(sink func(at int64, events []KVEvent)) error {
	p, ok := d.eng.(interface{ EnableKVEvents() })
	if !ok {
		return fmt.Errorf("engine driver: the engine %T does not publish KV events", d.eng)
	}
	p.EnableKVEvents()
	d.kvEventSink = sink
	return nil
}

// KVEventsCarryIdentity reports whether the engine's stored-block events name the adapter and the
// extra keys that keyed each block's hash (a KVEventsCarryIdentity method on the engine). An engine
// that does not say publishes events a router cannot tell an adapter's blocks apart by.
func (d *EngineDriver) KVEventsCarryIdentity() bool {
	q, ok := d.eng.(interface{ KVEventsCarryIdentity() bool })
	return ok && q.KVEventsCarryIdentity()
}

// KVEventsRefusal is why a router cannot index the engine's KV events, for an engine that says
// (a KVEventsRefusal method, the vLLM engine for a full-attention group at a block size
// other than its hash block size); nil otherwise.
func (d *EngineDriver) KVEventsRefusal() error {
	if q, ok := d.eng.(interface{ KVEventsRefusal() error }); ok {
		return q.KVEventsRefusal()
	}
	return nil
}

func tokenIDs(in []int32) []TokenID {
	out := make([]TokenID, len(in))
	for i, v := range in {
		out[i] = TokenID(v)
	}
	return out
}

// ServerSeriesSpan is the bin width of the engine's server time series and the last instant it
// recorded anything (0, 0 for an engine that records none: one without a ServerSeriesSpan query).
func (d *EngineDriver) ServerSeriesSpan() (interval, end int64) {
	if q, ok := d.eng.(interface{ ServerSeriesSpan() (int64, int64) }); ok {
		return q.ServerSeriesSpan()
	}
	return 0, 0
}

// ServerSeriesBlock is the engine's server time series as id, binned to end, as a block holding
// this one engine; nil for an engine that records none.
func (d *EngineDriver) ServerSeriesBlock(id string, end int64) (*ServerSeriesOutput, error) {
	q, ok := d.eng.(interface {
		ServerSeriesBlock(id string, end int64) ([]byte, error)
	})
	if !ok {
		return nil, nil
	}
	b, err := q.ServerSeriesBlock(id, end)
	if err != nil || b == nil {
		return nil, err
	}
	var out ServerSeriesOutput
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("engine driver: the engine's server series: %w", err)
	}
	return &out, nil
}

// CachedBlockHashes, CPUBlockHashes and TierBlockHashes are the hashes of the blocks the engine's
// prefix cache, its CPU KV tier and its secondary offload tiers publishing as medium name hold,
// sorted, for an engine that reports them; nil otherwise.
func (d *EngineDriver) CachedBlockHashes() []string {
	if q, ok := d.eng.(interface{ CachedBlockHashes() []string }); ok {
		return q.CachedBlockHashes()
	}
	return nil
}

func (d *EngineDriver) CPUBlockHashes() []string {
	if q, ok := d.eng.(interface{ CPUBlockHashes() []string }); ok {
		return q.CPUBlockHashes()
	}
	return nil
}

func (d *EngineDriver) TierBlockHashes(name string) []string {
	if q, ok := d.eng.(interface{ TierBlockHashes(string) []string }); ok {
		return q.TierBlockHashes(name)
	}
	return nil
}

// PostDecodeFixedOverhead is the host's fixed per-request work at completion.
func (d *EngineDriver) PostDecodeFixedOverhead() int64 { return d.cfg.PostDecodeFixedOverhead }

// Snapshot is the engine's state, for routing.
func (d *EngineDriver) Snapshot() engine.State { return d.eng.Snapshot() }

// QueueDepth and BatchSize are the engine's waiting and running counts.
func (d *EngineDriver) QueueDepth() int { return d.eng.Snapshot().Waiting }
func (d *EngineDriver) BatchSize() int  { return d.eng.Snapshot().Running }

// HasWork reports whether the engine holds a request.
func (d *EngineDriver) HasWork() bool { return len(d.reqs) > 0 }

// BusyUntil is when the GPU finishes the batches in flight.
func (d *EngineDriver) BusyUntil() int64 { return max(d.gpuFreeAt, d.pipelineDrainsAt) }

// EngineMetricsAt is what a scrape of the model server at t sees, from the engine's state.
func (d *EngineDriver) EngineMetricsAt(t int64) EngineMetrics {
	em := d.engineMetricsAt(t)
	if !d.emSeen || !em.sameState(d.lastEM) {
		d.emSeq++
		d.emSeen = true
		d.lastEM = em
	}
	em.Seq = d.emSeq
	return em
}

func (d *EngineDriver) engineMetricsAt(t int64) EngineMetrics {
	em := d.engineGaugesAt(t)
	// Use the engine's current publication on both scrape paths. Prometheus
	// retains old label sets, even two with the same update timestamp.
	if q, ok := d.eng.(interface{ PublishedLoRA() (string, int64, bool) }); ok {
		if names, at, published := q.PublishedLoRA(); published {
			em.AdapterUpdatedAt = at
			em.RunningAdapters = adapterList(names)
			sort.Strings(em.RunningAdapters)
			em.WaitingAdapters = append([]string(nil), em.RunningAdapters...)
		}
	}
	// The KV offload series, for an engine that reports them (an OffloadMetrics query). The info
	// series is static once published, so its count stands for it in sameState.
	if q, ok := d.eng.(interface {
		OffloadMetrics() ([]string, []map[string]string, int64, int64)
	}); ok {
		em.OffloadInfoKeys, em.OffloadInfo, em.OffloadLoadBytes, em.OffloadStoreBytes = q.OffloadMetrics()
	}
	// The tiering manager's own published series, for an engine that runs a tiering secondary tier.
	if q, ok := d.eng.(interface{ OffloadTieringMetrics() []engine.Family }); ok {
		em.OffloadTiering = q.OffloadTieringMetrics()
	}
	return em
}

func (d *EngineDriver) engineGaugesAt(t int64) EngineMetrics {
	if d.cfg.ScrapeEngineMetrics {
		// The engine's own published view (the compatibility engine's, at its last step end).
		m := d.eng.Metrics(t)
		v := func(name string) float64 {
			x, _ := m.Value(name)
			return x
		}
		em := EngineMetrics{PublishedAt: m.At, Waiting: int(v("num_requests_waiting")), Prompt: scrapedPromptCounters(m),
			Running: int(v("num_requests_running")), KVUsage: v("kv_cache_usage_perc"),
			Preemptions: int64(v("num_preemptions"))}
		if f, ok := m.Family("lora_requests_info"); ok && len(f.Samples) == 1 {
			// The adapters with a running or waiting request, as the engine's
			// lora_requests_info labels list them.
			em.AdapterUpdatedAt = m.At
			em.RunningAdapters = adapterList(f.Samples[0].Labels["running_lora_adapters"])
			em.WaitingAdapters = adapterList(f.Samples[0].Labels["waiting_lora_adapters"])
		}
		return em
	}
	s := d.eng.Snapshot()
	usage := 0.0
	if s.KVBlocksTotal > 0 {
		usage = float64(s.KVBlocksUsed) / float64(s.KVBlocksTotal)
	}
	var prompt PromptCounters
	if q, ok := d.eng.(publishedCounter); ok {
		prompt = readPromptCounters(q.PublishedCounter)
	}
	return EngineMetrics{PublishedAt: t, Waiting: s.Waiting, Running: s.Running, KVUsage: usage, Prompt: prompt,
		Preemptions: d.Metrics.PreemptionCount}
}

// adapterList splits a comma-joined adapter list; nil for none.
func adapterList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func int32s(ts []TokenID) []int32 {
	out := make([]int32, len(ts))
	for i, t := range ts {
		out[i] = int32(t)
	}
	return out
}

// engineRefused ends the run of an engine whose Schedule or Complete returned an error wrapping engine.ErrRefused,
// at now: the engine met a state its model refuses by name. The driver stops scheduling on it and gives every
// request it holds a fate, dropped as unservable, naming the cause (SIM-7); a request that arrives later is
// dropped the same way. It reports whether err was such a refusal; any other error is a failure of the run.
func (d *EngineDriver) engineRefused(err error, now int64) bool {
	if !errors.Is(err, engine.ErrRefused) {
		return false
	}
	if d.refused != nil {
		return true
	}
	d.refused = err
	d.refusal = &EngineRefusal{AtUs: now, Cause: refusalCause(err)}
	ids := make([]string, 0, len(d.reqs))
	for id := range d.reqs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	logrus.Warnf("engine refused at %d µs, ending its run: %v; its %d request(s) are dropped as unservable", now, err, len(ids))
	for _, id := range ids {
		if r := d.reqs[id]; r != nil {
			req := r.req
			d.dropReq(id)
			d.unserved = markUnserved(d.unserved, id)
			d.dropRefused(req, err, now)
		}
	}
	d.refusal.Held = len(ids)
	d.inFlight = nil
	return true
}

func markUnserved(m map[string]bool, id string) map[string]bool {
	if m == nil {
		m = map[string]bool{}
	}
	m[id] = true
	return m
}

// dropRefused records req as dropped unservable because the engine refused (engineRefused), and reports it done.
func (d *EngineDriver) dropRefused(req *Request, err error, at int64) {
	if d.refusal != nil {
		d.refusal.Dropped++ // by request: those held at the refusal and every arrival after it, in the same microsecond or later
	}
	d.Metrics.DroppedUnservable++
	d.Metrics.RecordUnserved(req, false)
	delete(d.Metrics.Requests, req.ID)
	// A drop reaches the done callback as StateQueued, as a request the engine refuses at Add does.
	req.State = StateQueued
	d.done(req, at)
}

// EngineRefusal is the engine's mid-run refusal as the driver recorded it (engineRefused).
type EngineRefusal struct {
	AtUs  int64
	Cause string
	// Held is the requests the engine held when it refused; Dropped is every request the refusal dropped: those
	// held and each that arrived after, in the same microsecond or later.
	Held    int
	Dropped int
}

// Refusal is the refusal that ended the engine's run, nil when it ran on.
func (d *EngineDriver) Refusal() *EngineRefusal { return d.refusal }

// refusalCause is the engine's statement of what it refuses, without the sentinel's own word in front.
func refusalCause(err error) string {
	return strings.TrimPrefix(err.Error(), engine.ErrRefused.Error()+": ")
}

// emittedOrderNames says whether order names as many requests as emitted holds and each of them
// is in it: then it is the engine's batch order and is followed; otherwise the driver sorts the
// ids itself. It allocates nothing, since it runs every step; an order that repeats one id while
// leaving another out is an engine fault its own tests catch.
func emittedOrderNames[V any](order []string, emitted map[string]V) bool {
	if len(order) != len(emitted) {
		return false
	}
	for _, id := range order {
		if _, ok := emitted[id]; !ok {
			return false
		}
	}
	return true
}
