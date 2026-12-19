package cubin

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"reflect"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// lz4Literals encodes src as LZ4 blocks of literal-only sequences (a valid block: the format's
// last sequence carries literals only).
func lz4Literals(src []byte) []byte {
	var out []byte
	n := len(src)
	if n < 15 {
		out = append(out, byte(n<<4))
	} else {
		out = append(out, 0xF0)
		r := n - 15
		for ; r >= 255; r -= 255 {
			out = append(out, 255)
		}
		out = append(out, byte(r))
	}
	return append(out, src...)
}

// The LZ4 decoder inverts a literal-only encoding of any input, and copies an overlapping match
// byte by byte (offset 1 repeats the last byte), as the block format defines.
func TestLZ4RoundTripAndOverlap(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, n := range []int{0, 1, 14, 15, 16, 269, 270, 271, 4096} {
		src := make([]byte, n)
		r.Read(src)
		got, err := lz4Block(lz4Literals(src), n)
		if err != nil || !bytes.Equal(got, src) {
			t.Fatalf("n=%d: err %v, equal %v", n, err, bytes.Equal(got, src))
		}
	}
	// token: 1 literal, match length 4+3=7; literal 'a'; offset 1; then a literals-only tail "b".
	blk := []byte{0x13, 'a', 1, 0, 0x10, 'b'}
	got, err := lz4Block(blk, 9)
	if err != nil || string(got) != "aaaaaaaab" {
		t.Fatalf("overlap copy: %q %v", got, err)
	}
	// offset 2 over 2 literals: the match re-reads bytes it has itself written.
	if got, err := lz4Block([]byte{0x24, 'a', 'b', 2, 0, 0x10, 'c'}, 11); err != nil || string(got) != "ababababab"+"c" {
		t.Fatalf("offset-2 overlap: %q %v", got, err)
	}
	for name, bad := range map[string][]byte{
		"offset beyond output": {0x13, 'a', 2, 0, 0x10, 'b'},
		"zero offset":          {0x13, 'a', 0, 0, 0x10, 'b'},
		"truncated offset":     {0x13, 'a', 1},
	} {
		if _, err := lz4Block(bad, 9); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := lz4Block(lz4Literals([]byte("abc")), 4); err == nil {
		t.Error("a block shorter than its declared size is not an error")
	}
}

// fatbinFrame writes one fatbin frame with the given entries, in the layout Fatbin reads.
func fatbinFrame(ents []Entry, compress func([]byte) []byte) []byte {
	var body bytes.Buffer
	for _, e := range ents {
		raw := e.Payload
		usize := uint64(0)
		if compress != nil && e.Kind == KindCubin {
			usize = uint64(len(raw))
			raw = compress(raw)
		}
		padded := (len(raw) + 7) &^ 7
		h := make([]byte, entryHeaderSize)
		binary.LittleEndian.PutUint16(h[0:], e.Kind)
		binary.LittleEndian.PutUint16(h[2:], 0x0101)
		binary.LittleEndian.PutUint32(h[4:], entryHeaderSize)
		binary.LittleEndian.PutUint32(h[8:], uint32(padded))
		binary.LittleEndian.PutUint32(h[16:], uint32(len(raw)))
		binary.LittleEndian.PutUint32(h[28:], e.SM)
		binary.LittleEndian.PutUint64(h[40:], e.Flags)
		binary.LittleEndian.PutUint64(h[56:], usize)
		body.Write(h)
		body.Write(raw)
		body.Write(make([]byte, padded-len(raw)))
	}
	f := make([]byte, fatHeaderSize)
	binary.LittleEndian.PutUint32(f[0:], FatbinMagic)
	binary.LittleEndian.PutUint16(f[4:], 1)
	binary.LittleEndian.PutUint16(f[6:], fatHeaderSize)
	binary.LittleEndian.PutUint64(f[8:], uint64(body.Len()))
	return append(f, body.Bytes()...)
}

// Fatbin returns the entries a frame was written with, payloads decompressed, whether they were
// stored plain, LZ4 or zstd; back-to-back frames with padding between them are all read.
func TestFatbinRoundTrip(t *testing.T) {
	ents := []Entry{
		{Kind: KindCubin, SM: 90, Flags: FlagArchSpecific, Payload: []byte("\x7fELF cubin for 90a")},
		{Kind: KindPTX, SM: 80, Payload: []byte(".version 8.0\n")},
		{Kind: KindCubin, SM: 100, Payload: bytes.Repeat([]byte("sass"), 100)},
	}
	enc, _ := zstd.NewWriter(nil)
	for name, comp := range map[string]func([]byte) []byte{
		"plain": nil,
		"lz4":   lz4Literals,
		"zstd":  func(b []byte) []byte { return enc.EncodeAll(b, nil) },
	} {
		buf := append(append(fatbinFrame(ents[:2], comp), make([]byte, 24)...), fatbinFrame(ents[2:], comp)...)
		got, err := Fatbin(buf)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, ents) {
			t.Errorf("%s: the entries read back differ from those written (%d read)", name, len(got))
		}
		if !got[0].ArchSpecific() || got[2].ArchSpecific() {
			t.Errorf("%s: the arch-specific flag is not read back", name)
		}
	}
}

// encodeRecords writes .nv.info records in the format Records reads.
func encodeRecords(rs []Record) []byte {
	var b []byte
	for _, r := range rs {
		if r.Format == 4 {
			b = append(b, 4, r.Attr, byte(len(r.Data)), byte(len(r.Data)>>8))
			b = append(b, r.Data...)
			continue
		}
		b = append(b, r.Format, r.Attr, byte(r.Value), byte(r.Value>>8))
	}
	return b
}

func words(w ...uint32) []byte {
	b := make([]byte, 4*len(w))
	for i, v := range w {
		binary.LittleEndian.PutUint32(b[4*i:], v)
	}
	return b
}

// Records inverts the record encoding, and an unknown format ends the list where it stands.
func TestRecordsRoundTrip(t *testing.T) {
	rs := []Record{
		{Format: 4, Attr: attrRegCount, Data: words(7, 168)},
		{Format: 3, Attr: attrMaxRegCount, Value: 128},
		{Format: 1, Attr: attrExplicitClust},
		{Format: 4, Attr: attrMaxThreads, Data: words(384, 1, 1)},
	}
	got, err := Records(encodeRecords(rs))
	if err != nil || !reflect.DeepEqual(got, rs) {
		t.Fatalf("got %+v %v", got, err)
	}
	stop := append(encodeRecords(rs[:1]), 9, 9, 0, 0)
	if got, err := Records(append(stop, encodeRecords(rs[1:])...)); err != nil || len(got) != 1 {
		t.Errorf("an unknown format did not end the list: %d records, %v", len(got), err)
	}
	if _, err := Records([]byte{4, attrRegCount, 200, 0, 1, 2}); err == nil {
		t.Error("an SVAL record that overruns its section is not an error")
	}
}

func TestScalarsAndDims(t *testing.T) {
	if v, ok := scalar(Record{Format: 3, Value: 255}); !ok || v != 255 {
		t.Errorf("HVAL: %d %v", v, ok)
	}
	if d, ok := dim3(Record{Format: 4, Data: words(128, 2, 1)}); !ok || d != (Dim3{128, 2, 1}) || d.Product() != 256 {
		t.Errorf("dim3: %v %v", d, ok)
	}
	if (Dim3{}).Product() != 1 {
		t.Error("an unrecorded dim3 multiplies as 1")
	}
}

func TestTKInfoReadsTheReleaseAndArch(t *testing.T) {
	note := []byte("\x00\x00ptxas\x00Cuda compilation tools, release 13.0, V13.0.88\x00-arch sm_90a -m 64 \x00")
	tk, opts := tkinfo(note)
	if tk != "V13.0.88" || archRx.FindStringSubmatch(opts)[1] != "sm_90a" {
		t.Errorf("tkinfo: %q %q", tk, opts)
	}
	if m := archRx.FindStringSubmatch("-arch sm_100f -m 64"); m == nil || m[1] != "sm_100f" {
		t.Errorf("family arch: %v", m)
	}
}

func TestParseRefusesNonCubins(t *testing.T) {
	for name, b := range map[string][]byte{
		"empty":   nil,
		"not elf": bytes.Repeat([]byte{1}, 64),
		"x86 elf": append([]byte("\x7fELF\x02\x01\x01\x00"), append(make([]byte, 10), append([]byte{62, 0}, make([]byte, 44)...)...)...),
	} {
		if _, err := Parse(b); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}
