package cubin

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/ianlancetaylor/demangle"
)

// EMCUDA is the ELF machine of a cubin.
const EMCUDA = 190

// EIATTR codes 0x00-0x40 (cudaparsers@0d2a9b4b src/cubin.rs NVInfoAttribute, enum order). A code
// above the table is kept by number; no name is asserted for it.
var eiattrNames = [...]string{
	"ERROR", "PAD", "IMAGE_SLOT", "JUMPTABLE_RELOCS", "CTAIDZ_USED", "MAX_THREADS", "IMAGE_OFFSET",
	"IMAGE_SIZE", "TEXTURE_NORMALIZED", "SAMPLER_INIT", "PARAM_CBANK", "SMEM_PARAM_OFFSETS",
	"CBANK_PARAM_OFFSETS", "SYNC_STACK", "TEXID_SAMPID_MAP", "EXTERNS", "REQNTID", "FRAME_SIZE",
	"MIN_STACK_SIZE", "SAMPLER_FORCE_UNNORMALIZED", "BINDLESS_IMAGE_OFFSETS", "BINDLESS_TEXTURE_BANK",
	"BINDLESS_SURFACE_BANK", "KPARAM_INFO", "SMEM_PARAM_SIZE", "CBANK_PARAM_SIZE", "QUERY_NUMATTRIB",
	"MAXREG_COUNT", "EXIT_INSTR_OFFSETS", "S2RCTAID_INSTR_OFFSETS", "CRS_STACK_SIZE", "NEED_CNP_WRAPPER",
	"NEED_CNP_PATCH", "EXPLICIT_CACHING", "ISTYPEP_USED", "MAX_STACK_SIZE", "SUQ_USED",
	"LD_CACHEMOD_INSTR_OFFSETS", "LOAD_CACHE_REQUEST", "ATOM_SYS_INSTR_OFFSETS", "COOP_GROUP_INSTR_OFFSETS",
	"COOP_GROUP_MAX_REGIDS", "SW1850030_WAR", "WMMA_USED", "HAS_PRE_V10_OBJECT", "ATOMF16_EMUL_INSTR_OFFSETS",
	"ATOM16_EMUL_INSTR_REG_MAP", "REGCOUNT", "SW2393858_WAR", "INT_WARP_WIDE_INSTR_OFFSETS", "SHARED_SCRATCH",
	"STATISTICS", "INDIRECT_BRANCH_TARGETS", "SW2861232_WAR", "SW_WAR", "CUDA_API_VERSION", "NUM_MBARRIERS",
	"MBARRIER_INSTR_OFFSETS", "COROUTINE_RESUME_ID_OFFSETS", "SAM_REGION_STACK_SIZE",
	"PER_REG_TARGET_PERF_STATS", "CTA_PER_CLUSTER", "EXPLICIT_CLUSTER", "MAX_CLUSTER_RANK", "INSTR_REG_MAP",
}

// The codes read below, by their index in eiattrNames.
const (
	attrParamCBank     = 0x0a
	attrMaxThreads     = 0x05
	attrReqNTid        = 0x10
	attrFrameSize      = 0x11
	attrMinStack       = 0x12
	attrCBankParamSize = 0x19
	attrMaxRegCount    = 0x1b
	attrMaxStack       = 0x23
	attrRegCount       = 0x2f
	attrNumMBarriers   = 0x38
	attrCTAPerCluster  = 0x3d
	attrExplicitClust  = 0x3e
	attrMaxClusterRank = 0x3f
)

// AttrName names an EIATTR code, or gives it in hex above the table.
func AttrName(code uint8) string {
	if int(code) < len(eiattrNames) {
		return eiattrNames[code]
	}
	return fmt.Sprintf("0x%02x", code)
}

// Record is one .nv.info record: EIFMT_NVAL/BVAL/HVAL (formats 1-3) carry a u16 inline;
// EIFMT_SVAL (format 4) carries a u16 size and that many bytes.
type Record struct {
	Format uint8
	Attr   uint8
	Value  uint16 // formats 1-3
	Data   []byte // format 4
}

// Words returns an SVAL record's payload as little-endian u32s.
func (r Record) Words() []uint32 {
	w := make([]uint32, len(r.Data)/4)
	for i := range w {
		w[i] = binary.LittleEndian.Uint32(r.Data[4*i:])
	}
	return w
}

// Records parses a .nv.info section. A record of an unknown format ends the parse, as in the
// reference readers; a record that overruns the section is an error.
func Records(data []byte) ([]Record, error) {
	var out []Record
	for i := 0; i+4 <= len(data); {
		f, a, v := data[i], data[i+1], binary.LittleEndian.Uint16(data[i+2:])
		switch f {
		case 4:
			if i+4+int(v) > len(data) {
				return out, fmt.Errorf("nv.info: record %s at %d overruns the section", AttrName(a), i)
			}
			out = append(out, Record{Format: f, Attr: a, Data: data[i+4 : i+4+int(v)]})
			i += 4 + int(v)
		case 1, 2, 3:
			out = append(out, Record{Format: f, Attr: a, Value: v})
			i += 4
		default:
			return out, nil
		}
	}
	return out, nil
}

// Dim3 is an (x, y, z) attribute; the zero value means not recorded.
type Dim3 [3]uint32

// Product is x*y*z, with an unrecorded axis read as 1.
func (d Dim3) Product() uint32 {
	p := uint32(1)
	for _, v := range d {
		if v > 0 {
			p *= v
		}
	}
	return p
}

// Kernel is one entry function's compiler-decided facts. A field the cubin does not record is
// zero, and Has says which were recorded.
type Kernel struct {
	Name      string // mangled
	Demangled string
	// Regs is EIATTR_REGCOUNT: registers per thread at launch.
	Regs uint32
	// MaxReg is EIATTR_MAXREG_COUNT: the cap ptxas used (__launch_bounds__ or -maxrregcount).
	MaxReg uint32
	// FrameSize is EIATTR_FRAME_SIZE: the per-thread local-memory stack frame. ptxas spill counts
	// are not stored in a cubin; the frame is the recorded upper bound on spills plus local arrays.
	FrameSize uint32
	MinStack  uint32
	MaxStack  uint32
	// StaticSmem is the size of the NOBITS section .nv.shared.<kernel>. Dynamic shared memory is a
	// launch argument and is not in the cubin.
	StaticSmem uint64
	TextBytes  uint64
	// MaxThreads is EIATTR_MAX_THREADS (__launch_bounds__ / .maxntid), ReqNTid EIATTR_REQNTID.
	MaxThreads, ReqNTid Dim3
	// CTAPerCluster is EIATTR_CTA_PER_CLUSTER (__cluster_dims__); ExplicitCluster EIATTR_EXPLICIT_CLUSTER.
	CTAPerCluster   Dim3
	ExplicitCluster bool
	MaxClusterRank  uint32
	NumMBarriers    uint32
	ParamBytes      uint32
	// Attrs are the EIATTR codes the kernel's own .nv.info section carries, sorted.
	Attrs []uint8
	Has   Has
}

// Has records which optional facts the cubin carried.
type Has struct {
	Regs, MaxReg, FrameSize, MaxThreads, ReqNTid, CTAPerCluster, MaxClusterRank, NumMBarriers bool
}

// Cubin is one cubin's facts.
type Cubin struct {
	SM         uint32 // from the ELF e_flags
	ABIVersion uint8
	ELFFlags   uint32
	ELFVersion uint32 // e_version as recorded
	// Toolkit is the CUDA release string the compiler stamped in .note.nv.tkinfo, such as
	// "V13.0.88"; ToolOptions the ptxas options string beside it ("-arch sm_90a -m 64").
	// Empty when the note is absent.
	Toolkit     string
	ToolOptions string
	// TargetArch is the -arch of ToolOptions (sm_90, sm_90a, sm_100f, ...): the target ptxas
	// compiled for, the authoritative arch of the cubin. Empty when the note is absent.
	TargetArch string
	Kernels    []Kernel
}

// Arch is the cubin's target in sm_* form: TargetArch when the compiler recorded it, else
// sm_<SM> from the ELF header (which does not carry the a/f suffix).
func (c Cubin) Arch() string {
	if c.TargetArch != "" {
		return c.TargetArch
	}
	return fmt.Sprintf("sm_%d", c.SM)
}

// smOf reads the SM from e_flags: bits 8-15 for ELF ABI version >= 8 (CUDA 12.8+ cubins), bits
// 0-7 before (round 3, cubin_facts.py extract). The a/f suffix is not read from e_flags: in the
// pinned wheels sm_90 and sm_90a cubins carry identical e_flags (0x6005a04), so the suffix comes
// from the compiler's own -arch (tkinfo), cross-checked with the fatbin entry flag.
func smOf(abi uint8, flags uint32) uint32 {
	if abi >= 8 {
		return (flags >> 8) & 0xff
	}
	return flags & 0xff
}

// ErrNotCubin is returned for an ELF that is not EM_CUDA.
var ErrNotCubin = errors.New("cubin: not an EM_CUDA ELF")

// Parse reads one cubin.
func Parse(b []byte) (c Cubin, err error) {
	if len(b) < 64 || !bytes.HasPrefix(b, []byte("\x7fELF")) || b[4] != 2 || b[5] != 1 {
		return Cubin{}, ErrNotCubin
	}
	if binary.LittleEndian.Uint16(b[18:]) != EMCUDA {
		return Cubin{}, ErrNotCubin
	}
	defer func() { // debug/elf is hardened, but a cubin is untrusted input: no panic escapes.
		if r := recover(); r != nil {
			err = fmt.Errorf("cubin: malformed ELF: %v", r)
		}
	}()
	// Some cuBLAS cubins carry e_version 123 where every other cubin carries EV_CURRENT (1); the
	// section layout is the standard one. debug/elf refuses an e_version that differs from
	// e_ident[EI_VERSION], so the reader keeps the recorded value (ELFVersion) and parses a copy
	// with e_version set to e_ident's.
	elfVersion := binary.LittleEndian.Uint32(b[20:])
	if elfVersion != uint32(b[6]) {
		b = append([]byte(nil), b...)
		binary.LittleEndian.PutUint32(b[20:], uint32(b[6]))
	}
	f, err := elf.NewFile(bytes.NewReader(b))
	if err != nil {
		return Cubin{}, fmt.Errorf("cubin: %w", err)
	}
	c.ABIVersion = b[8]
	c.ELFVersion = elfVersion
	c.ELFFlags = binary.LittleEndian.Uint32(b[48:])
	c.SM = smOf(c.ABIVersion, c.ELFFlags)

	data := func(s *elf.Section) ([]byte, error) {
		if s.Type == elf.SHT_NOBITS {
			return nil, nil
		}
		if s.Size > uint64(len(b)) {
			return nil, fmt.Errorf("section %s larger than the file", s.Name)
		}
		return s.Data()
	}
	by := map[string]*elf.Section{}
	for _, s := range f.Sections {
		by[s.Name] = s
	}
	if s := by[".note.nv.tkinfo"]; s != nil {
		if d, err := data(s); err == nil {
			c.Toolkit, c.ToolOptions = tkinfo(d)
			if m := archRx.FindStringSubmatch(c.ToolOptions); m != nil {
				c.TargetArch = m[1]
			}
		}
	}
	syms, _ := f.Symbols() // a cubin with no symbol table has no global records to key
	global := map[uint32]map[uint8]uint32{}
	if s := by[".nv.info"]; s != nil {
		d, err := data(s)
		if err != nil {
			return Cubin{}, err
		}
		recs, err := Records(d)
		if err != nil {
			return Cubin{}, err
		}
		for _, r := range recs {
			if r.Format == 4 && len(r.Data) >= 8 {
				w := r.Words()
				if global[w[0]] == nil {
					global[w[0]] = map[uint8]uint32{}
				}
				global[w[0]][r.Attr] = w[1]
			}
		}
	}
	symIndex := map[string]uint32{}
	for i, s := range syms {
		if elf.ST_TYPE(s.Info) == elf.STT_FUNC {
			symIndex[s.Name] = uint32(i + 1) // Symbols() drops the null symbol at index 0
		}
	}
	for _, s := range f.Sections {
		name, ok := strings.CutPrefix(s.Name, ".nv.info.")
		if !ok || name == "" {
			continue
		}
		d, err := data(s)
		if err != nil {
			return Cubin{}, err
		}
		recs, err := Records(d)
		if err != nil {
			return Cubin{}, err
		}
		k := Kernel{Name: name, Demangled: demangle.Filter(name, demangle.NoClones)}
		if t := by[".text."+name]; t != nil {
			k.TextBytes = t.Size
		}
		if sh := by[".nv.shared."+name]; sh != nil {
			k.StaticSmem = sh.Size
		}
		if idx, ok := symIndex[name]; ok {
			g := global[idx]
			k.Regs, k.Has.Regs = lookup(g, attrRegCount)
			k.FrameSize, k.Has.FrameSize = lookup(g, attrFrameSize)
			k.MinStack, _ = lookup(g, attrMinStack)
			k.MaxStack, _ = lookup(g, attrMaxStack)
		}
		seen := map[uint8]bool{}
		for _, r := range recs {
			seen[r.Attr] = true
			switch r.Attr {
			case attrMaxThreads:
				k.MaxThreads, k.Has.MaxThreads = dim3(r)
			case attrReqNTid:
				k.ReqNTid, k.Has.ReqNTid = dim3(r)
			case attrCTAPerCluster:
				k.CTAPerCluster, k.Has.CTAPerCluster = dim3(r)
			case attrExplicitClust:
				k.ExplicitCluster = true
			case attrMaxRegCount:
				k.MaxReg, k.Has.MaxReg = scalar(r)
			case attrMaxClusterRank:
				k.MaxClusterRank, k.Has.MaxClusterRank = scalar(r)
			case attrNumMBarriers:
				k.NumMBarriers, k.Has.NumMBarriers = scalar(r)
			case attrParamCBank:
				if w := r.Words(); len(w) >= 2 {
					k.ParamBytes = w[1] >> 16
				}
			case attrCBankParamSize:
				if k.ParamBytes == 0 {
					k.ParamBytes, _ = scalar(r)
				}
			}
		}
		for a := range seen {
			k.Attrs = append(k.Attrs, a)
		}
		sort.Slice(k.Attrs, func(i, j int) bool { return k.Attrs[i] < k.Attrs[j] })
		c.Kernels = append(c.Kernels, k)
	}
	sort.Slice(c.Kernels, func(i, j int) bool { return c.Kernels[i].Name < c.Kernels[j].Name })
	return c, nil
}

func lookup(g map[uint8]uint32, a uint8) (uint32, bool) {
	v, ok := g[a]
	return v, ok
}

func scalar(r Record) (uint32, bool) {
	if r.Format == 4 {
		if w := r.Words(); len(w) > 0 {
			return w[0], true
		}
		return 0, false
	}
	return uint32(r.Value), true
}

func dim3(r Record) (Dim3, bool) {
	var d Dim3
	if r.Format != 4 {
		return d, false
	}
	w := r.Words()
	copy(d[:], w)
	return d, len(w) > 0
}

var (
	releaseRx = regexp.MustCompile(`V\d+\.\d+\.\d+`)
	archRx    = regexp.MustCompile(`-arch (sm_\d+[af]?)\b`)
)

// tkinfo reads the printable strings of .note.nv.tkinfo: the tool's release ("Cuda compilation
// tools, release 13.0, V13.0.88") and its options string.
func tkinfo(d []byte) (toolkit, options string) {
	for _, s := range bytes.Split(d, []byte{0}) {
		str := strings.TrimFunc(string(s), func(r rune) bool { return r < 0x20 || r > 0x7e })
		if toolkit == "" {
			if m := releaseRx.FindString(str); m != "" && strings.Contains(str, "release") {
				toolkit = m
			}
		}
		if options == "" && strings.Contains(str, "-arch") {
			options = str
		}
	}
	return toolkit, options
}

// Image is one cubin found in a file, with where it came from.
type Image struct {
	Member string // the file inside the wheel
	// FatbinSM and FatbinArchSpecific are the fatbin entry header's; zero for a bare cubin.
	FatbinSM           uint32
	FatbinArchSpecific bool
	Bare               bool
	Cubin              Cubin
}

// PTXEntry is a PTX entry of a fatbin (JIT-compiled by the driver at load; no facts).
type PTXEntry struct {
	Member string
	SM     uint32
}

// ReadFile reads every cubin in one file: a bare cubin, or a host ELF's .nv_fatbin and
// __nv_relfatbin sections. wantSM filters by SM (nil keeps all). A file that is neither is
// reported with ok false and no error.
func ReadFile(member string, r io.ReaderAt, size int64, wantSM func(uint32) bool) (imgs []Image, ptx []PTXEntry, ok bool, err error) {
	head := make([]byte, 64)
	if n, _ := r.ReadAt(head, 0); n < 20 || !bytes.HasPrefix(head, []byte("\x7fELF")) {
		return nil, nil, false, nil
	}
	if binary.LittleEndian.Uint16(head[18:]) == EMCUDA {
		b := make([]byte, size)
		if _, err := r.ReadAt(b, 0); err != nil && err != io.EOF {
			return nil, nil, true, err
		}
		c, err := Parse(b)
		if err != nil {
			return nil, nil, true, fmt.Errorf("%s: %w", member, err)
		}
		if wantSM == nil || wantSM(c.SM) {
			imgs = append(imgs, Image{Member: member, Bare: true, Cubin: c})
		}
		return imgs, nil, true, nil
	}
	f, err := elf.NewFile(r)
	if err != nil {
		return nil, nil, false, nil // not an ELF we read (e.g. a 32-bit or foreign object)
	}
	for _, s := range f.Sections {
		if s.Name != ".nv_fatbin" && s.Name != "__nv_relfatbin" && s.Name != ".cask_resource" {
			continue
		}
		d, err := s.Data()
		if err != nil {
			return nil, nil, true, fmt.Errorf("%s %s: %w", member, s.Name, err)
		}
		ents, err := Fatbin(d)
		if err != nil {
			return nil, nil, true, fmt.Errorf("%s: %w", member, err)
		}
		for _, e := range ents {
			switch e.Kind {
			case KindPTX:
				ptx = append(ptx, PTXEntry{Member: member, SM: e.SM})
			case KindCubin:
				if wantSM != nil && !wantSM(e.SM) {
					continue
				}
				if !bytes.HasPrefix(e.Payload, []byte("\x7fELF")) {
					continue
				}
				c, err := Parse(e.Payload)
				if err != nil {
					return nil, nil, true, fmt.Errorf("%s sm_%d: %w", member, e.SM, err)
				}
				imgs = append(imgs, Image{Member: member, FatbinSM: e.SM, FatbinArchSpecific: e.ArchSpecific(), Cubin: c})
			}
		}
	}
	return imgs, ptx, true, nil
}

// archName is the form Arch returns.
var archName = regexp.MustCompile(`^sm_\d+[af]?$`)
