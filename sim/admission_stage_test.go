package sim

import (
	"math/rand"
	"sort"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"pgregory.net/rapid"
)

// renderJob is one request offered to a AdmissionStage.
type renderJob struct{ arrival, service int64 }

func drawRenderJobs(rt *rapid.T) []renderJob {
	n := rapid.IntRange(1, 40).Draw(rt, "requests")
	jobs := make([]renderJob, n)
	for i := range jobs {
		jobs[i] = renderJob{
			arrival: rapid.Int64Range(0, 5_000).Draw(rt, "arrival"),
			service: rapid.Int64Range(0, 2_000).Draw(rt, "service"),
		}
	}
	sort.SliceStable(jobs, func(a, b int) bool { return jobs[a].arrival < jobs[b].arrival })
	return jobs
}

// TestAdmissionStage_EachServerIsAFIFOQueueOfItsThreads is INV-R1's queue law. For every admission
// sequence in arrival order: a render starts no earlier than its arrival and lasts exactly its
// service; a server never runs more renders at once than it has threads; a request waits only
// while every thread of its server is busy (work-conserving); renders on a server start in
// arrival order (FIFO); and requests go to the servers round-robin.
func TestAdmissionStage_EachServerIsAFIFOQueueOfItsThreads(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		servers := rapid.IntRange(1, 3).Draw(rt, "servers")
		workers := rapid.IntRange(1, 3).Draw(rt, "workers")
		jobs := drawRenderJobs(rt)
		r, err := newStage(servers, workers)
		if err != nil {
			rt.Fatal(err)
		}
		type span struct{ start, end int64 }
		byServer := make([][]span, servers)
		for i, j := range jobs {
			done := r.Admit(j.arrival, j.service)
			start := done - j.service
			if start < j.arrival {
				rt.Fatalf("request %d starts at %d before it arrives at %d", i, start, j.arrival)
			}
			s := i % servers
			if start > j.arrival {
				busy := 0
				for _, p := range byServer[s] {
					if p.start <= j.arrival && j.arrival < p.end {
						busy++
					}
				}
				if busy < workers {
					rt.Fatalf("request %d waits from %d to %d with only %d of server %d's %d threads busy",
						i, j.arrival, start, busy, s, workers)
				}
			}
			if prev := byServer[s]; len(prev) > 0 && start < prev[len(prev)-1].start {
				rt.Fatalf("request %d starts at %d, before the earlier arrival's start %d on server %d",
					i, start, prev[len(prev)-1].start, s)
			}
			byServer[s] = append(byServer[s], span{start, done})
		}
		for s, spans := range byServer {
			for _, p := range spans {
				if p.start == p.end {
					continue
				}
				running := 0
				for _, q := range spans {
					if q.start <= p.start && p.start < q.end {
						running++
					}
				}
				if running > workers {
					rt.Fatalf("server %d runs %d renders at %d with %d threads", s, running, p.start, workers)
				}
			}
		}
		if r.Admitted() != int64(len(jobs)) {
			rt.Fatalf("Rendered = %d, want every admission (%d)", r.Admitted(), len(jobs))
		}
	})
}

// TestAdmissionStage_FreeOrUncontendedRenderIsTheBareOverhead is the metamorphic edge of INV-R1: a
// render that costs nothing, or a stage with a thread for every request, finishes each request
// at arrival + service -- exactly the uncontended per-request delay of an inert front end.
func TestAdmissionStage_FreeOrUncontendedRenderIsTheBareOverhead(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		jobs := drawRenderJobs(rt)
		free, _ := newStage(rapid.IntRange(1, 3).Draw(rt, "servers"), rapid.IntRange(1, 3).Draw(rt, "workers"))
		wide, _ := newStage(1, len(jobs))
		for i, j := range jobs {
			if got := free.Admit(j.arrival, 0); got != j.arrival {
				rt.Fatalf("free render of request %d finishes at %d, want its arrival %d", i, got, j.arrival)
			}
			if got := wide.Admit(j.arrival, j.service); got != j.arrival+j.service {
				rt.Fatalf("uncontended render of request %d finishes at %d, want %d", i, got, j.arrival+j.service)
			}
		}
		if free.WaitTicks() != 0 || wide.WaitTicks() != 0 {
			rt.Fatalf("waits %d and %d, want none", free.WaitTicks(), wide.WaitTicks())
		}
	})
}

// newStage is a stage of the given servers and workers each.
func newStage(servers, workers int) (*AdmissionStage, error) {
	return NewAdmissionStage(plan.AdmissionQueue{Servers: servers, WorkersPerServer: workers})
}

func TestNewAdmissionStage_RefusesAnEmptyStage(t *testing.T) {
	for _, c := range [][2]int{{0, 0}, {1, 0}, {-1, 1}, {1, -1}} {
		if _, err := newStage(c[0], c[1]); err == nil {
			t.Errorf("newStage(%d, %d) accepted", c[0], c[1])
		}
	}
}

// GIVEN random arrival-ordered demands with serial parts on a stage of q queues of w workers
// WHEN they are admitted
// THEN (laws of the serial resource, one per queue) a demand of no serial ticks is Admit's to the
// tick on an identical stage; within a queue the serial holds never overlap and follow each
// request's service; a request releases its server no earlier than arrival + service + serial;
// and the requests of one queue never wait on another queue's resource.
func TestAdmissionStage_SerialPartsHoldTheQueuesOneLock(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for trial := 0; trial < 200; trial++ {
		q := plan.AdmissionQueue{Servers: 1 + r.Intn(3), WorkersPerServer: 1 + r.Intn(5)}
		a, _ := NewAdmissionStage(q)
		b, _ := NewAdmissionStage(q)
		at := int64(0)
		type hold struct{ start, end int64 }
		locks := make([][]hold, q.Queues())
		for i := 0; i < 60; i++ {
			at += int64(r.Intn(400))
			svc := int64(r.Intn(1000))
			if i%3 == 0 { // a demand of no serial ticks is Admit's on an identical stage
				if x, y := a.AdmitSerial(at, svc, 0), b.Admit(at, svc); x != y {
					t.Fatalf("trial %d: AdmitSerial(.., 0) %d, Admit %d", trial, x, y)
				}
				continue
			}
			ser := 1 + int64(r.Intn(300))
			queue := a.next
			done := a.AdmitSerial(at, svc, ser)
			b.AdmitSerial(at, svc, ser)
			if done < at+svc+ser {
				t.Fatalf("trial %d: released at %d before arrival+service+serial %d", trial, done, at+svc+ser)
			}
			locks[queue] = append(locks[queue], hold{done - ser, done})
		}
		for s, hs := range locks {
			for k := 1; k < len(hs); k++ {
				if hs[k].start < hs[k-1].end {
					t.Fatalf("trial %d queue %d: lock holds overlap: %+v then %+v", trial, s, hs[k-1], hs[k])
				}
			}
		}
	}
	// Independence: on two queues of many workers, a burst serialises within each queue only.
	q := plan.AdmissionQueue{Servers: 2, WorkersPerServer: 8}
	s, _ := NewAdmissionStage(q)
	var last [2]int64
	for i := 0; i < 8; i++ {
		last[i%2] = s.AdmitSerial(0, 100, 50)
	}
	// Four requests per queue: the lock holds stack from the end of the parallel service.
	if want := int64(100 + 4*50); last[0] != want || last[1] != want {
		t.Errorf("per-queue release of the last request %v, want %d each", last, want)
	}
}
