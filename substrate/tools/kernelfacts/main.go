// Command kernelfacts writes, or checks, substrate/registry/kernelfacts from the manifest there
// and the pinned wheels (DESIGN_R4 §8.0.2, §8.0.6). It reads the wheels as data; nothing in them
// is executed.
//
//	go run ./substrate/tools/kernelfacts -wheels ~/.cache/blis-invariance/wheels            # write
//	go run ./substrate/tools/kernelfacts -wheels ~/.cache/blis-invariance/wheels -check     # verify
//
// -check re-reads every wheel, checks its sha256 against the manifest and the committed file,
// and fails when a committed facts file differs from what the wheel gives.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/kernel/kernelfacts"
)

func main() {
	dir := flag.String("dir", "substrate/registry/kernelfacts", "the facts directory (manifest.yaml and the facts files)")
	wheels := flag.String("wheels", "", "a directory holding the manifest's wheels (searched recursively by file name)")
	checkOnly := flag.Bool("check", false, "compare with the committed files instead of writing")
	only := flag.String("only", "", "only the library versions whose <library>-<version> contains this")
	flag.Parse()
	if *wheels == "" {
		fmt.Fprintln(os.Stderr, "kernelfacts: -wheels is required")
		os.Exit(2)
	}
	m, err := kernelfacts.LoadManifest(filepath.Join(*dir, "manifest.yaml"))
	if err != nil {
		fail(err)
	}
	found := map[string]string{}
	_ = filepath.WalkDir(*wheels, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".whl") {
			found[filepath.Base(p)] = p
		}
		return nil
	})
	bad := 0
	for _, lib := range m.Libraries {
		name := lib.FileName()
		if *only != "" && !strings.Contains(name, *only) {
			continue
		}
		wp, ok := found[lib.Wheel.File]
		if !ok {
			fail(fmt.Errorf("%s: wheel %s not under %s (fetch it from %s)", name, lib.Wheel.File, *wheels, lib.Wheel.URL))
		}
		f, err := kernelfacts.Build(lib, wp)
		if err != nil {
			fail(err)
		}
		out, err := f.Marshal()
		if err != nil {
			fail(err)
		}
		path := filepath.Join(*dir, name+kernelfacts.Ext)
		if *checkOnly {
			have, err := kernelfacts.ReadData(path)
			if err != nil || !bytes.Equal(have, out) {
				fmt.Fprintf(os.Stderr, "kernelfacts: %s is not what %s gives; regenerate it\n", path, lib.Wheel.File)
				bad++
			}
			continue
		}
		if err := kernelfacts.WriteData(path, out); err != nil {
			fail(err)
		}
		n := 0
		for _, g := range f.Groups {
			n += len(g.Kernels)
		}
		fmt.Fprintf(os.Stderr, "kernelfacts: %s: %d groups, %d kernels\n", path, len(f.Groups), n)
	}
	if bad > 0 {
		os.Exit(1)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "kernelfacts:", err)
	os.Exit(1)
}
