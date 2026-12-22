package main

import (
	"bytes"
	"strings"
	"testing"
)

// configiq-assets lists what is downloaded and configiq-excluded what is declared not read; the
// two never name one file, and the excluded list holds no file the revision pins.
func TestConfigiqAssetsAndExcludedAreDisjoint(t *testing.T) {
	const dir = "../../../catalog/ledger"
	var assets, excluded, errb bytes.Buffer
	if code := run([]string{"configiq-assets", dir}, &assets, &errb); code != 0 {
		t.Fatalf("configiq-assets: %d %s", code, errb.String())
	}
	if code := run([]string{"configiq-excluded", dir}, &excluded, &errb); code != 0 {
		t.Fatalf("configiq-excluded: %d %s", code, errb.String())
	}
	pinned := map[string]bool{}
	for _, l := range strings.Fields(assets.String()) {
		pinned[l] = true
	}
	n := 0
	for _, l := range strings.Split(strings.TrimSpace(excluded.String()), "\n") {
		n++
		if pinned[l] || !strings.HasPrefix(l, "pairs/") {
			t.Errorf("excluded %q is pinned or not a pair file", l)
		}
	}
	if n == 0 {
		t.Error("the committed configiq source declares no excluded pair")
	}
}
