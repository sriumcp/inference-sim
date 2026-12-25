// Command unmeasured-models names the models that lack a measurement of onboarding: how unevenly a
// model uses its routed experts, and how many drafted tokens it accepts with each of its drafters.
// Both depend on the weights and the text, so no configuration file states them.
//
// Usage:
//
//	unmeasured-models [-catalog DIR] [-registry DIR] [MODEL]...
//
// It reads the embedded catalog and registry unless a directory is given, and every model unless
// some are named. It writes one line per missing measurement and exits 0 when none is missing, 1
// when some are, and 2 on misuse, data that does not load or a name that is no model. How to
// measure: substrate/registry/experiments/invariance/e2e/cpu_measure/README.md.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/load"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unmeasured-models", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o load.Options
	fs.StringVar(&o.Catalog, "catalog", "", "a catalog directory (default: the embedded catalog)")
	fs.StringVar(&o.Registry, "registry", "", "a registry directory (default: the embedded registry)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	d, err := load.Open(o)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	for _, name := range fs.Args() {
		if !slices.Contains(d.Models(), name) {
			_, _ = fmt.Fprintf(stderr, "%s is not a model of the catalog\n", name)
			return 2
		}
	}
	missing := 0
	for _, u := range d.Unmeasured() {
		if fs.NArg() > 0 && !slices.Contains(fs.Args(), u.Model) {
			continue
		}
		missing++
		_, _ = fmt.Fprintln(stdout, u)
	}
	if missing > 0 {
		return 1
	}
	return 0
}
