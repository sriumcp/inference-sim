// Command meter is the blis command that also writes, when BLIS_METER names a file, what the
// run asked of the memory allocator: the number of heap objects and their bytes.
package main

import (
	"fmt"
	"os"
	"runtime"

	"github.com/inference-sim/inference-sim/cmd/blismain"
)

func main() {
	defer func() {
		p := os.Getenv("BLIS_METER")
		if p == "" {
			return
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if err := os.WriteFile(p, fmt.Appendf(nil, "%d %d\n", m.Mallocs, m.TotalAlloc), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}()
	blismain.Main()
}
