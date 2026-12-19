package kernelfacts

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const dataDir = "../../registry/kernelfacts"

var (
	tableOnce sync.Once
	table     *Table
	tableErr  error
)

func committed(t *testing.T) *Table {
	t.Helper()
	tableOnce.Do(func() { table, tableErr = Load(dataDir) })
	if tableErr != nil {
		t.Fatal(tableErr)
	}
	return table
}

// Per-block limits of the architectures the facts cover (CUDA C++ Programming Guide, "Technical
// Specifications per Compute Capability": 1024 threads per block, 255 registers per thread, 64K
// 32-bit registers per SM, 48 KB of static shared memory per block, and opt-in shared memory per
// block of 163 KB on 8.0 and 227 KB on 9.0 and 10.0).
var smemPerBlock = map[string]uint64{"sm_80": 163 << 10, "sm_90": 227 << 10, "sm_100": 227 << 10}

func base(arch string) string { return strings.TrimRight(arch, "af") }

// Laws every committed kernel obeys, whatever its library: the facts are what a valid launch on
// the device permits.
func TestCommittedFactsObeyTheArchitectureLimits(t *testing.T) {
	tab := committed(t)
	n := 0
	for _, f := range tab.Files {
		for _, g := range f.Groups {
			if !DeviceRuns(g.Arch, g.Arch) {
				t.Fatalf("%s %s: group device %s", f.Library, g.Variant, g.Arch)
			}
			for _, k := range g.Kernels {
				n++
				at := f.Library + " " + g.Variant + " " + k.Name
				lim, ok := smemPerBlock[base(k.Arch)]
				switch {
				case !ok:
					t.Fatalf("%s: arch %s has no stated limit", at, k.Arch)
				case !DeviceRuns(g.Arch, k.Arch):
					t.Errorf("%s: compiled for %s, which a %s device does not run", at, k.Arch, g.Arch)
				case k.Regs == 0 || k.Regs > 255:
					t.Errorf("%s: %d registers", at, k.Regs)
				case k.MaxReg != 0 && k.Regs > k.MaxReg:
					t.Errorf("%s: %d registers above its cap %d", at, k.Regs, k.MaxReg)
				case k.StaticSmem > 48<<10 || k.StaticSmem > lim:
					t.Errorf("%s: %d bytes of static shared memory", at, k.StaticSmem)
				}
				for _, d := range [][3]uint32{k.MaxThreads, k.ReqThreads} {
					thr := uint64(1)
					for _, v := range d {
						if v > 0 {
							thr *= uint64(v)
						}
					}
					if thr > 1024 {
						t.Errorf("%s: %d threads per block", at, thr)
					}
					if d != ([3]uint32{}) && thr*uint64(k.Regs) > 64<<10 {
						t.Errorf("%s: %d threads at %d registers do not fit one SM's register file", at, thr, k.Regs)
					}
				}
				c := uint64(1)
				for _, v := range k.Cluster {
					if v > 0 {
						c *= uint64(v)
					}
				}
				if c > 16 || (c > 1 && base(k.Arch) == "sm_80") {
					t.Errorf("%s: cluster %v", at, k.Cluster)
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("no committed kernel facts")
	}
}

// Every file is in the canonical form Marshal writes, so the generator's output and the
// committed bytes are one thing; decoding then encoding is the identity.
func TestCommittedFilesRoundTrip(t *testing.T) {
	paths, _ := filepath.Glob(filepath.Join(dataDir, "*.json"))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := LoadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out, err := f.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out, raw) {
			t.Errorf("%s does not round-trip through Marshal", p)
		}
		if !json.Valid(raw) {
			t.Errorf("%s is not JSON", p)
		}
	}
}

// Every manifest entry has its file, every file an entry, and each group's census counts it.
func TestManifestAndFilesAgree(t *testing.T) {
	m, err := LoadManifest(filepath.Join(dataDir, "manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ManifestLibrary{}
	for _, l := range m.Libraries {
		want[l.FileName()] = l
	}
	paths, _ := filepath.Glob(filepath.Join(dataDir, "*.json"))
	if len(paths) != len(want) {
		t.Errorf("%d facts files for %d manifest entries", len(paths), len(want))
	}
	for _, p := range paths {
		stem := strings.TrimSuffix(filepath.Base(p), ".json")
		l, ok := want[stem]
		if !ok {
			t.Errorf("%s has no manifest entry", p)
			continue
		}
		f, err := LoadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if f.Wheel != l.Wheel || f.Library != l.Library || f.Version != l.Version {
			t.Errorf("%s: wheel or identity differs from the manifest", p)
		}
		claimed := map[string]int{}
		for _, g := range f.Groups {
			claimed[g.Arch] += len(g.Kernels)
		}
		census := map[string]int{}
		for _, c := range f.Census {
			census[c.Arch] += c.Claimed
			if c.Claimed > c.Kernels {
				t.Errorf("%s: census %s/%s claims %d of %d", p, c.Arch, c.Compiled, c.Claimed, c.Kernels)
			}
		}
		for a, n := range claimed {
			if n > census[a] {
				t.Errorf("%s: %d kernels committed on %s, the census claims %d", p, n, a, census[a])
			}
		}
	}
}

// The key holds what L2 reads (library, version, variant, device, code hash, toolchain): change
// any one and the lookup misses; the code hash changes with the wheel and with the device.
func TestKeyCompleteness(t *testing.T) {
	tab := committed(t)
	k := tab.Keys()[0]
	if _, err := tab.Lookup(k); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Key){
		"library": func(k *Key) { k.Library += "x" }, "version": func(k *Key) { k.Version += "x" },
		"variant": func(k *Key) { k.Variant += "x" }, "arch": func(k *Key) { k.Arch += "x" },
		"code hash": func(k *Key) { k.CodeHash = "0" + k.CodeHash[1:] }, "toolchain": func(k *Key) { k.Toolchain += "x" },
	} {
		m := k
		mut(&m)
		if _, err := tab.Lookup(m); err == nil {
			t.Errorf("a key with another %s still finds facts", name)
		}
	}
	w := Wheel{File: "a.whl", SHA256: "00"}
	in := BinaryHashInputs(w, []string{"m"})
	w2 := w
	w2.SHA256 = "01"
	if CodeHash("l", "v", "sm_90a", in) == CodeHash("l", "v", "sm_90a", BinaryHashInputs(w2, []string{"m"})) ||
		CodeHash("l", "v", "sm_90a", in) == CodeHash("l", "v", "sm_100a", in) {
		t.Error("the code hash does not cover the wheel or the device")
	}
}

func TestDeviceRuns(t *testing.T) {
	for _, c := range []struct {
		dev, arch string
		want      bool
	}{
		{"sm_90a", "sm_90", true}, {"sm_90a", "sm_90a", true}, {"sm_100a", "sm_100f", true},
		{"sm_100a", "sm_100", true}, {"sm_100a", "sm_90", false}, {"sm_90a", "sm_80", false},
		{"sm_103a", "sm_100a", false}, {"sm_100a", "sm_100a", true}, {"sm_100f", "sm_100a", false},
	} {
		if got := DeviceRuns(c.dev, c.arch); got != c.want {
			t.Errorf("DeviceRuns(%s, %s) = %v", c.dev, c.arch, got)
		}
	}
}
