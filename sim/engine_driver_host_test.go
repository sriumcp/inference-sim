package sim

import (
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// ledFIFO is a FIFO whose every step takes 400 us, 100 of them host work no kernel covers, of 150 us of host work in all.
type ledFIFO struct{ *enginetest.FIFO }

func (ledFIFO) StepTimeClasses(engine.Batch) (engine.Duration, map[string]int64) {
	us := int64(time.Microsecond)
	return 400, map[string]int64{string(kernel.ClassUncoveredHost): 100 * us, "rest": 300 * us}
}
func (ledFIFO) HostIssue(engine.Batch) (ahead, issued engine.Duration) { return 100, 150 }

// GIVEN steps of 400 us that hold 100 us of host work no kernel covers, and 150 us of host work in all
// WHEN they are launched on an idle device, 60 us before the device is free, long before it, and right behind another launch
// THEN the device waits for the 100 us, for the 40 us left of them, for none, and for what is left once the host has turned to it;
// the class times sum to the step each time.
func TestAStepIsLaunchedBesideTheOneBefore(t *testing.T) {
	for _, c := range []struct {
		name                         string
		now, gpuFree, hostFree, want int64
	}{
		{"idle", 1000, 0, 0, 400},
		{"60 us early", 1000, 1060, 0, 340},
		{"long before", 1000, 5000, 0, 300},
		{"behind another launch", 1000, 1060, 1040, 380},
	} {
		fifo, err := enginetest.NewFIFO(enginetest.FIFOConfig{MaxRunning: 4, TokenBudget: 64, StepBaseUs: 100, StepPerTokenUs: 1})
		if err != nil {
			t.Fatal(err)
		}
		d := &EngineDriver{eng: ledFIFO{fifo}, gpuFreeAt: c.gpuFree, hostFreeAt: c.hostFree}
		start, end, classes := d.timeBatchClasses(engine.Batch{}, c.now, true)
		var sum int64
		for _, ns := range classes {
			sum += ns
		}
		if end-start != c.want || sum != c.want*int64(time.Microsecond) {
			t.Errorf("%s: the step takes %d us, its classes %d ns, want %d us", c.name, end-start, sum, c.want)
		}
		if want := max(c.now, c.hostFree) + 150; d.hostFreeAt != want {
			t.Errorf("%s: the host is free at %d, want %d", c.name, d.hostFreeAt, want)
		}
	}
}
