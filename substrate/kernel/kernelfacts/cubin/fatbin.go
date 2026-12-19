// Package cubin reads the compiled-kernel facts the CUDA toolchain records in its own outputs: the
// fatbin containers inside a host shared object, the cubins (ELF, machine EM_CUDA) inside them or
// shipped bare, and each kernel's .nv.info EIATTR records. It is a pure reader: nothing is
// executed, and every input is treated as untrusted bytes (a malformed input is an error, never a
// panic; the fuzz tests hold that).
//
// Layout sources (none is published by NVIDIA; each is a reverse-engineered description checked
// against cuobjdump by its authors, and against round 3's Python reader here):
//   - fatbin container: VivekPanyam/cudaparsers@0d2a9b4b29c620551fad0020ef38d61f07c2ff3c
//     src/fatbin.rs (FatbinHeader, FatbinData); n-eiling/cuda-fatbin-decompression
//     fatbin-decompress.c (the same layout, LZ4 payloads); jiegec/fatbinary fatbinary.ksy.
//   - .nv.info records and EIATTR codes 0x00-0x40: cudaparsers@0d2a9b4b src/cubin.rs
//     (NVInfoFormat, NVInfoAttribute).
//   - zstd payloads: RFC 8878 section 3.1.1 frame magic 28 b5 2f fd; LZ4 block format otherwise
//     (lz4/lz4 doc/lz4_Block_format.md).
//
// The reader is a Go port of substrate/registry/experiments/invariance/lowering/cubin_facts.py
// (round 3), with the same reading rules, so the two can be compared kernel for kernel.
package cubin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// FatbinMagic is the u32 that starts every fatbin frame (cudaparsers src/fatbin.rs).
const FatbinMagic = 0xBA55ED50

// FlagArchSpecific is fatbin entry flag 0x100000. It is set on every entry of a library built only
// for 9.0a (vllm-flash-attn CMakeLists.txt FA3_ARCHS "9.0a"), and in libraries built for both 9.0
// and 9.0a the unflagged copies are arch-guard stubs (round 3, cubin_facts.py). It is read as the
// "a" (arch-specific) suffix; no public document defines the bit, so Entry also reports the ELF's
// own arch-specific flag and the reader's consumers can check the two agree.
const FlagArchSpecific = 0x100000

// Entry kinds (cudaparsers src/fatbin.rs).
const (
	KindPTX   = 1
	KindCubin = 2
)

// Entry is one fatbin entry: its header and its (decompressed) payload.
type Entry struct {
	Kind    uint16
	SM      uint32 // e.g. 90, 100
	Flags   uint64
	Payload []byte
}

// ArchSpecific reports the fatbin's arch-specific flag.
func (e Entry) ArchSpecific() bool { return e.Flags&FlagArchSpecific != 0 }

const (
	fatHeaderSize   = 16
	entryHeaderSize = 64
	// maxPayload bounds one decompressed payload so a hostile header cannot ask for an
	// unbounded allocation. The largest cubin in the pinned wheels is under 64 MiB.
	maxPayload = 1 << 30
)

var errTruncated = errors.New("fatbin: truncated")

// Fatbin reads every entry of every fatbin frame in buf. Frames sit back to back (with padding)
// in one .nv_fatbin section, so it scans for the magic, as the reference readers do. A frame
// with an unknown version is skipped. A payload that does not decompress is an error.
func Fatbin(buf []byte) ([]Entry, error) {
	var out []Entry
	magic := make([]byte, 4)
	binary.LittleEndian.PutUint32(magic, FatbinMagic)
	pos := 0
	for {
		i := bytes.Index(buf[pos:], magic)
		if i < 0 {
			return out, nil
		}
		pos += i
		if pos+fatHeaderSize > len(buf) {
			return out, nil
		}
		ver := binary.LittleEndian.Uint16(buf[pos+4:])
		hsize := int(binary.LittleEndian.Uint16(buf[pos+6:]))
		fatSize := binary.LittleEndian.Uint64(buf[pos+8:])
		if ver != 1 || hsize < fatHeaderSize || fatSize > uint64(len(buf)) {
			pos += 4
			continue
		}
		p := pos + hsize
		stop := p + int(fatSize)
		if stop > len(buf) {
			return nil, errTruncated
		}
		for p+entryHeaderSize <= stop {
			kind := binary.LittleEndian.Uint16(buf[p:])
			ehs := int(binary.LittleEndian.Uint32(buf[p+4:]))
			padded := uint64(binary.LittleEndian.Uint32(buf[p+8:]))
			psize := uint64(binary.LittleEndian.Uint32(buf[p+16:]))
			sm := binary.LittleEndian.Uint32(buf[p+28:])
			flags := binary.LittleEndian.Uint64(buf[p+40:])
			usize := binary.LittleEndian.Uint64(buf[p+56:])
			if ehs < entryHeaderSize || kind == 0 {
				break
			}
			body := p + ehs
			if uint64(body)+padded > uint64(stop) || psize > padded && usize != 0 {
				return nil, fmt.Errorf("fatbin: entry at %d overruns its frame", p)
			}
			e := Entry{Kind: kind, SM: sm, Flags: flags}
			if kind == KindCubin || kind == KindPTX {
				// The payload is psize bytes, padded to padded; the reference readers take the
				// padded span for an uncompressed entry, which adds only trailing zeros.
				n := padded
				if psize > 0 && psize <= padded {
					n = psize
				}
				raw := buf[body : body+int(n)]
				pl, err := decompress(raw, usize)
				if err != nil {
					return nil, fmt.Errorf("fatbin: entry at %d (sm_%d): %w", p, sm, err)
				}
				e.Payload = pl
			}
			out = append(out, e)
			p = body + int(padded)
		}
		pos = max(stop, pos+4)
	}
}

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

func decompress(raw []byte, usize uint64) ([]byte, error) {
	if usize == 0 {
		return raw, nil
	}
	if usize > maxPayload {
		return nil, fmt.Errorf("uncompressed size %d above the %d bound", usize, maxPayload)
	}
	if bytes.HasPrefix(raw, zstdMagic) {
		d, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxPayload), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		defer d.Close()
		out, err := d.DecodeAll(raw, make([]byte, 0, usize))
		if err != nil {
			return nil, fmt.Errorf("zstd: %w", err)
		}
		return out, nil
	}
	return lz4Block(raw, int(usize))
}

// lz4Block decodes one LZ4 block (lz4/lz4 doc/lz4_Block_format.md) of known decompressed size.
func lz4Block(src []byte, size int) ([]byte, error) {
	dst := make([]byte, 0, size)
	i := 0
	for i < len(src) {
		tok := src[i]
		i++
		lit := int(tok >> 4)
		if lit == 15 {
			for {
				if i >= len(src) {
					return nil, errors.New("lz4: truncated literal length")
				}
				b := src[i]
				i++
				lit += int(b)
				if b != 255 {
					break
				}
			}
		}
		if lit > len(src)-i || len(dst)+lit > size {
			return nil, errors.New("lz4: literal run overruns")
		}
		dst = append(dst, src[i:i+lit]...)
		i += lit
		if i == len(src) {
			break // the last sequence has literals only
		}
		if i+2 > len(src) {
			return nil, errors.New("lz4: truncated offset")
		}
		off := int(src[i]) | int(src[i+1])<<8
		i += 2
		if off == 0 || off > len(dst) {
			return nil, errors.New("lz4: bad match offset")
		}
		ml := int(tok & 15)
		if ml == 15 {
			for {
				if i >= len(src) {
					return nil, errors.New("lz4: truncated match length")
				}
				b := src[i]
				i++
				ml += int(b)
				if b != 255 {
					break
				}
			}
		}
		ml += 4
		if len(dst)+ml > size {
			return nil, errors.New("lz4: match overruns the declared size")
		}
		start := len(dst) - off
		for k := 0; k < ml; k++ { // overlapping copies are byte by byte by definition
			dst = append(dst, dst[start+k])
		}
	}
	if len(dst) != size {
		return nil, fmt.Errorf("lz4: decoded %d bytes, header says %d", len(dst), size)
	}
	return dst, nil
}
