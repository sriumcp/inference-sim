package llmd

import (
	"fmt"
	"iter"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"
)

// watchdog bounds how long (wall clock) a coroutine may run without yielding. Router work takes no
// simulated time, so a coroutine that does not yield is blocked on something the runtime cannot
// see — an unconverted blocking call — and the simulation would otherwise hang. It can abort a run
// (a panic, never a result) but never changes one: a run that completes is the same run whether or
// not the watchdog was armed. A coroutine starved of CPU for two minutes on an overloaded host would
// trip it falsely; that host-dependent abort is the accepted price of failing loudly over hanging.
const watchdog = 2 * time.Minute

// scheduler runs the router's goroutines as coroutines under a single baton. Exactly one of the
// simulation goroutine and the coroutines runs at any time, so the router's shared state is never
// touched concurrently and the order of its operations depends only on the order of simulation
// events, never on the Go scheduler (INV-6).
//
// A coroutine runs from the moment it is spawned until it finishes or parks. A parked coroutine is
// resumed by settle once its ready predicate holds; predicates only read state that changes while
// the baton is held, so settle sees a consistent view.
type scheduler struct {
	current  *coroutine   // the baton holder; nil while the simulation goroutine runs
	parked   []*coroutine // parked coroutines in spawn order
	nextID   int
	live     int
	settling bool
	// settled, when set, runs after each settle on the simulation goroutine: it observes what the
	// router's goroutines did (it must not resume them; it may schedule events).
	settled func()
	// The watchdog (watch): baton is the id of the coroutine holding the baton, -1 while the
	// simulation goroutine runs; switches counts baton handoffs. Both are read by the watchdog
	// timer's goroutine, so a handoff costs two atomic stores and no timer operation.
	baton    atomic.Int64
	switches atomic.Uint64
	// watching is whether a watchdog check is scheduled; the watchdog stops itself once the
	// scheduler is idle, so a finished run's scheduler is not kept alive by its timer.
	watching atomic.Bool
	// lastSwitches and strikes are the watchdog's own state, touched only by its checks, which
	// run one after another.
	lastSwitches uint64
	strikes      int
}

// A coroutine is a runtime coroutine (iter.Pull): handing it the baton (next) and taking it back
// (yield) switch goroutines directly, without the Go scheduler waking an OS thread for each switch as
// a channel handoff does. Only one of the simulation goroutine and the coroutines runs at any time
// either way, so the order of every router operation is the same (INV-6).
type coroutine struct {
	id     int
	next   func() (struct{}, bool)
	yield  func(struct{}) bool
	ready  func() bool
	done   bool
	panicV any
	stack  []byte
}

func newScheduler() *scheduler {
	s := &scheduler{}
	s.baton.Store(-1)
	return s
}

// spawn starts fn as a coroutine and runs it until it finishes or parks.
func (s *scheduler) spawn(fn func()) {
	c := &coroutine{id: s.nextID}
	s.nextID++
	s.live++
	c.next, _ = iter.Pull(func(yield func(struct{}) bool) {
		c.yield = yield
		defer func() {
			if r := recover(); r != nil {
				c.panicV = r
				c.stack = debug.Stack()
			}
			c.done = true
		}()
		fn()
	})
	s.run(c)
}

// run hands the baton to c and takes it back when c finishes or parks.
func (s *scheduler) run(c *coroutine) {
	prev := s.current
	s.current = c
	s.hand(c)
	c.next()
	s.hand(prev)
	s.current = prev
	if c.done {
		s.live--
		if c.panicV != nil {
			panic(fmt.Sprintf("llmd: router coroutine %d panicked: %v\n%s", c.id, c.panicV, c.stack))
		}
	}
}

// watchEvery is the watchdog's period: a coroutine is reported once it has held the baton across
// three consecutive checks with no handoff, so for at least watchdog.
const watchEvery = watchdog / 2

// hand records that c (nil: the simulation goroutine) now holds the baton, and starts the
// watchdog on the first handoff.
func (s *scheduler) hand(c *coroutine) {
	id := int64(-1)
	if c != nil {
		id = int64(c.id)
	}
	s.baton.Store(id)
	s.switches.Add(1)
	if !s.watching.Load() && s.watching.CompareAndSwap(false, true) {
		time.AfterFunc(watchEvery, s.watch) //blis:wallclock-ok diagnostic watchdog: may abort a run, never changes its results
	}
}

// watch is the watchdog's check, on the timer's goroutine. It ends a run whose coroutine held the
// baton for watchdog without yielding: the simulation goroutine is blocked handing it the baton,
// so only this goroutine can report it.
func (s *scheduler) watch() {
	id, n := s.baton.Load(), s.switches.Load()
	if id >= 0 && n == s.lastSwitches {
		s.strikes++
	} else {
		s.strikes = 0
	}
	idle := id < 0 && n == s.lastSwitches
	s.lastSwitches = n
	if s.strikes >= 2 {
		panic(fmt.Sprintf("llmd: router coroutine %d ran %v without yielding: it is blocked on a wait the "+
			"hosting runtime cannot observe (an unconverted blocking call in the router fork)", id, watchdog))
	}
	if idle {
		s.watching.Store(false)
		// A handoff between the check and the store saw the watchdog still scheduled: take it up.
		if s.switches.Load() == n || !s.watching.CompareAndSwap(false, true) {
			return
		}
	}
	time.AfterFunc(watchEvery, s.watch) //blis:wallclock-ok diagnostic watchdog: may abort a run, never changes its results
}

// park blocks the current coroutine until ready holds.
func (s *scheduler) park(ready func() bool) {
	if ready() {
		return
	}
	c := s.current
	if c == nil {
		panic("llmd: the router blocked on the simulation goroutine; only router coroutines may wait")
	}
	c.ready = ready
	s.parked = append(s.parked, c)
	c.yield(struct{}{})
}

// settle resumes parked coroutines whose predicates hold, in spawn order, until none is ready.
// It runs only on the simulation goroutine; a call from inside a coroutine is a no-op because the
// simulation goroutine settles once the coroutine yields.
func (s *scheduler) settle() {
	if s.current != nil || s.settling {
		return
	}
	s.settling = true
	defer func() {
		s.settling = false
		if s.settled != nil {
			s.settled()
		}
	}()
	for {
		progressed := false
		for i := 0; i < len(s.parked); {
			c := s.parked[i]
			if !c.ready() {
				i++
				continue
			}
			s.parked = slices.Delete(s.parked, i, i+1)
			s.run(c)
			progressed = true
		}
		if !progressed {
			return
		}
		slices.SortFunc(s.parked, func(a, b *coroutine) int { return a.id - b.id })
	}
}

// drain resumes ready coroutines newest first until none is ready. It is used at shutdown, where
// cancelling the root context readies every loop at once and a parent loop may wait for its
// children to exit.
func (s *scheduler) drain() {
	for {
		progressed := false
		for i := len(s.parked) - 1; i >= 0; i-- {
			if i >= len(s.parked) {
				continue
			}
			c := s.parked[i]
			if !c.ready() {
				continue
			}
			s.parked = slices.Delete(s.parked, i, i+1)
			s.run(c)
			progressed = true
		}
		if !progressed {
			return
		}
	}
}

// Live returns the number of coroutines that have not finished.
func (s *scheduler) Live() int { return s.live }
