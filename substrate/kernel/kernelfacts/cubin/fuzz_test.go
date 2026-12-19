package cubin

import (
	"bytes"
	"testing"
)

// The reader is fed untrusted bytes: no input may panic, and what it returns obeys its own
// bounds (a payload never larger than the bound, an arch name always sm_<n>[a|f]).
func FuzzFatbin(f *testing.F) {
	f.Add(fatbinFrame([]Entry{{Kind: KindCubin, SM: 90, Payload: []byte("\x7fELF")}}, nil))
	f.Add(fatbinFrame([]Entry{{Kind: KindCubin, SM: 90, Payload: bytes.Repeat([]byte("x"), 40)}}, lz4Literals))
	f.Fuzz(func(t *testing.T, b []byte) {
		ents, err := Fatbin(b)
		if err != nil {
			return
		}
		for _, e := range ents {
			if len(e.Payload) > maxPayload {
				t.Fatalf("payload %d above the bound", len(e.Payload))
			}
		}
	})
}

func FuzzRecords(f *testing.F) {
	f.Add(encodeRecords([]Record{{Format: 4, Attr: attrRegCount, Data: words(1, 2)}, {Format: 3, Attr: 0x1b, Value: 9}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		rs, err := Records(b)
		if err != nil {
			return
		}
		if got, err := Records(encodeRecords(rs)); err != nil || len(got) != len(rs) {
			t.Fatalf("re-encoding %d records read back %d (%v)", len(rs), len(got), err)
		}
	})
}

func FuzzParse(f *testing.F) {
	f.Add([]byte("\x7fELF\x02\x01\x01"))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := Parse(b)
		if err != nil {
			return
		}
		if a := c.Arch(); !archName.MatchString(a) {
			t.Fatalf("arch %q", a)
		}
	})
}

func FuzzLZ4(f *testing.F) {
	f.Add([]byte{0x13, 'a', 1, 0, 0x10, 'b'}, 9)
	f.Fuzz(func(t *testing.T, b []byte, n int) {
		if n < 0 || n > 1<<16 {
			return
		}
		out, err := lz4Block(b, n)
		if err == nil && len(out) != n {
			t.Fatalf("decoded %d, declared %d", len(out), n)
		}
	})
}
