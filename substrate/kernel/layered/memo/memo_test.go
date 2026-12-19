// Original to blis. EXPERIMENTAL: the memo framework's laws, in both builds (memos on, and
// -tags blis_nomemo, which CI's memos-off job runs).

package memo

import (
	"errors"
	"testing"
)

// Every memo returns f's value, memo on or off; with memos on, f runs once per entry and never
// again, and with memos off on every lookup.
func TestMemosAreTransparent(t *testing.T) {
	calls := 0
	sq := func(x int) int { calls++; return x * x }
	tb := NewTable(10, sq)
	afterBuild := calls
	for x := 0; x <= 10; x++ {
		if tb.Get(x) != x*x {
			t.Fatalf("table at %d", x)
		}
	}
	if On && (afterBuild != 11 || calls != 11) || !On && (afterBuild != 0 || calls != 11) {
		t.Fatalf("on %v: %d calls building, %d after", On, afterBuild, calls)
	}

	calls = 0
	fr := NewFrozen([]string{"a", "bb"}, func(k string) int { calls++; return len(k) })
	if fr.Get("bb") != 2 || fr.Get("a") != 1 || fr.Get("bb") != 2 {
		t.Fatal("frozen")
	}
	if On && calls != 2 || !On && calls != 3 {
		t.Fatalf("on %v: %d frozen calls", On, calls)
	}

	calls = 0
	var c Cache[[2]int, int]
	f := func(k [2]int) (int, error) { calls++; return k[0] + k[1], nil }
	for i := 0; i < 3; i++ {
		if v, err := c.Get([2]int{1, 2}, f); v != 3 || err != nil {
			t.Fatal(v, err)
		}
	}
	if On && (calls != 1 || c.Len() != 1) || !On && (calls != 3 || c.Len() != 0) {
		t.Fatalf("on %v: %d cache calls, %d kept", On, calls, c.Len())
	}
	boom := errors.New("boom")
	if _, err := c.Get([2]int{9, 9}, func([2]int) (int, error) { return 0, boom }); err != boom {
		t.Fatal(err)
	}
	if _, err := c.Get([2]int{9, 9}, f); err != nil {
		t.Fatal("an error was remembered")
	}
}

func TestOutsideTheDomainPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"table":  func() { NewTable(2, func(x int) int { return x }).Get(3) },
		"frozen": func() { NewFrozen([]int{1}, func(x int) int { return x }).Get(2) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil && (On || name == "table") {
					t.Fatal("no panic")
				}
			}()
			f()
		})
	}
}
