package kernelfacts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/kernel/kernelfacts/cubin"
)

// smOfDevice is the SM number of a device class (sm_90a -> 90).
func smOfDevice(d string) (uint32, error) {
	var sm uint32
	if _, err := fmt.Sscanf(strings.TrimRight(d, "af"), "sm_%d", &sm); err != nil {
		return 0, fmt.Errorf("device %q is not sm_<n>[a|f]", d)
	}
	return sm, nil
}

type claim struct {
	v       ManifestVariant
	match   *regexp.Regexp
	members *regexp.Regexp
}

// Build reads one wheel and writes its facts File for the manifest entry. The wheel's sha256
// must equal the manifest's. Every kernel runnable on a listed device is counted in the census;
// those a variant claims are committed, grouped by (variant, device, toolchain).
func Build(m ManifestLibrary, wheelPath string) (*File, error) {
	var sms []uint32
	for _, d := range m.Devices {
		sm, err := smOfDevice(d)
		if err != nil {
			return nil, err
		}
		sms = append(sms, sm)
	}
	want := func(sm uint32) bool {
		for _, s := range sms {
			if s == sm {
				return true
			}
		}
		return false
	}
	res, err := cubin.ReadWheel(wheelPath, want)
	if err != nil {
		return nil, err
	}
	if res.SHA256 != m.Wheel.SHA256 {
		return nil, fmt.Errorf("%s: sha256 %s, the manifest records %s", wheelPath, res.SHA256, m.Wheel.SHA256)
	}
	var claims []claim
	for _, v := range m.Variants {
		c := claim{v: v}
		if c.match, err = regexp.Compile(v.Match); err != nil {
			return nil, fmt.Errorf("%s %s variant %s: %w", m.Library, m.Version, v.Variant, err)
		}
		if v.Members != "" {
			if c.members, err = regexp.Compile(v.Members); err != nil {
				return nil, err
			}
		}
		claims = append(claims, c)
	}
	type gk struct{ variant, device, tk string }
	groups := map[gk]*Group{}
	members := map[gk]map[string]bool{}
	census := map[[2]string]*Census{}
	ordinal := map[string]int{}
	for _, im := range res.Images {
		ci := ordinal[im.Member]
		ordinal[im.Member]++
		arch := im.Cubin.Arch()
		if im.Cubin.TargetArch == "" && im.FatbinArchSpecific {
			arch += "a"
		}
		tk := "cuda " + im.Cubin.Toolkit
		if im.Cubin.Toolkit == "" {
			tk = "cuda unrecorded"
		}
		for _, dev := range m.Devices {
			if !DeviceRuns(dev, arch) {
				continue
			}
			ck := [2]string{dev, arch}
			if census[ck] == nil {
				census[ck] = &Census{Arch: dev, Compiled: arch}
			}
			for _, k := range im.Cubin.Kernels {
				census[ck].Kernels++
				name := k.Demangled
				if name == "" {
					name = k.Name
				}
				var hit *claim
				for i := range claims {
					c := &claims[i]
					if c.match.MatchString(name) && (c.members == nil || c.members.MatchString(im.Member)) {
						if hit != nil {
							return nil, fmt.Errorf("%s %s: kernel %s is claimed by %s and %s", m.Library, m.Version, k.Name, hit.v.Variant, c.v.Variant)
						}
						hit = c
					}
				}
				if hit == nil {
					continue
				}
				census[ck].Claimed++
				key := gk{hit.v.Variant, dev, tk}
				if groups[key] == nil {
					groups[key] = &Group{Variant: hit.v.Variant, Arch: dev, Toolchain: tk}
					members[key] = map[string]bool{}
				}
				members[key][im.Member] = true
				groups[key].Kernels = append(groups[key].Kernels, Kernel{
					Name: k.Name, Regs: k.Regs, MaxReg: k.MaxReg, Frame: k.FrameSize, StaticSmem: k.StaticSmem,
					MaxThreads: k.MaxThreads, ReqThreads: k.ReqNTid, Cluster: k.CTAPerCluster, MBarriers: k.NumMBarriers, Arch: arch, Member: im.Member, Cubin: ci,
				})
			}
		}
	}
	f := &File{Kind: FileKind, Library: m.Library, Version: m.Version, Wheel: m.Wheel, PinnedBy: m.PinnedBy, Extractor: Extractor}
	for _, c := range census {
		f.Census = append(f.Census, *c)
	}
	sort.Slice(f.Census, func(i, j int) bool {
		a, b := f.Census[i], f.Census[j]
		return a.Arch+" "+a.Compiled < b.Arch+" "+b.Compiled
	})
	for key, g := range groups {
		var ms []string
		for mm := range members[key] {
			ms = append(ms, mm)
		}
		sort.Strings(ms)
		g.HashInputs = BinaryHashInputs(m.Wheel, ms)
		g.CodeHash = CodeHash(m.Library, g.Variant, g.Arch, g.HashInputs)
		sort.Slice(g.Kernels, func(i, j int) bool { return g.Kernels[i].Less(g.Kernels[j]) })
		g.Kernels = dedupe(g.Kernels)
		f.Groups = append(f.Groups, *g)
	}
	sort.Slice(f.Groups, func(i, j int) bool {
		a, b := f.Groups[i], f.Groups[j]
		return a.Variant+"\x00"+a.Arch+"\x00"+a.Toolchain < b.Variant+"\x00"+b.Arch+"\x00"+b.Toolchain
	})
	for _, v := range m.Variants {
		found := false
		for _, g := range f.Groups {
			found = found || g.Variant == v.Variant
		}
		if !found {
			return nil, fmt.Errorf("%s %s: variant %s claims no kernel on %v", m.Library, m.Version, v.Variant, m.Devices)
		}
	}
	return f, nil
}

// dedupe drops exact duplicates (one kernel compiled into two members with equal facts).
func dedupe(ks []Kernel) []Kernel {
	out := ks[:0]
	for i, k := range ks {
		if i > 0 && k == ks[i-1] {
			continue
		}
		out = append(out, k)
	}
	return out
}

// Marshal writes a File canonically: one kernel per line, so diffs stay readable.
func (f *File) Marshal() ([]byte, error) {
	var b bytes.Buffer
	head := struct {
		Kind      string   `json:"kind"`
		Library   string   `json:"library"`
		Version   string   `json:"version"`
		Wheel     Wheel    `json:"wheel"`
		PinnedBy  []string `json:"pinned_by"`
		Extractor string   `json:"extractor"`
		Census    []Census `json:"census"`
	}{f.Kind, f.Library, f.Version, f.Wheel, f.PinnedBy, f.Extractor, f.Census}
	hb, err := json.MarshalIndent(head, "", " ")
	if err != nil {
		return nil, err
	}
	b.Write(bytes.TrimSuffix(bytes.TrimSpace(hb), []byte("\n}")))
	b.WriteString(",")
	b.WriteString("\n \"groups\": [")
	for gi, g := range f.Groups {
		if gi > 0 {
			b.WriteString(",")
		}
		gh := g
		gh.Kernels = nil
		x, err := json.Marshal(gh)
		if err != nil {
			return nil, err
		}
		x = bytes.TrimSuffix(x, []byte(`,"kernels":null}`))
		b.WriteString("\n  ")
		b.Write(x)
		b.WriteString(`,"kernels":[`)
		prev := ""
		for ki, k := range g.Kernels {
			if ki > 0 {
				b.WriteString(",")
			}
			kb, err := encodeKernel(k, prev, g.members())
			if err != nil {
				return nil, err
			}
			prev = k.Name
			b.WriteString("\n   ")
			b.Write(kb)
		}
		b.WriteString("]}")
	}
	b.WriteString("\n ]\n}\n")
	return b.Bytes(), nil
}
