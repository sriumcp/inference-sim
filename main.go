package main

import (
	"os"
	"runtime"
	"runtime/pprof"

	"github.com/inference-sim/inference-sim/cmd/blismain"
)

func main() {
	if p := os.Getenv("BLIS_CPUPROF"); p != "" {
		f, _ := os.Create(p)
		pprof.StartCPUProfile(f)
		defer pprof.StopCPUProfile()
	}
	if p := os.Getenv("BLIS_MEMPROF"); p != "" {
		runtime.MemProfileRate = 4096
		defer func() { f, _ := os.Create(p); pprof.Lookup("allocs").WriteTo(f, 0); f.Close() }()
	}
	blismain.Main()
}
