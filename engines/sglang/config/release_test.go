package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// GIVEN every release a pool may name, and nightly builds of main on every day of the half year the table dates
// WHEN each is asked what it runs
// THEN a nightly runs, thing by thing, what its release or the next one does, and what it took from the next one a later
// nightly of the same release has too; and a name that is no release, or whose day is no day, is refused with the key's name.
func TestANightlyStandsBetweenItsReleaseAndTheNext(t *testing.T) {
	fields := func(name string) []any {
		r, err := ReleaseOf(name)
		if err != nil {
			t.Fatal(err)
		}
		v, out := reflect.ValueOf(r), []any(nil)
		for i := range v.NumField() {
			out = append(out, v.Field(i).Interface())
		}
		return out
	}
	taken := 0
	for i, release := range named {
		here, next := fields(release), fields("")
		if i+1 < len(named) {
			next = fields(named[i+1])
		}
		has := make([]bool, len(here))
		for day := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC); day.Before(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); day = day.AddDate(0, 0, 1) {
			name := release + "+" + day.Format("20060102")
			for f, got := range fields(name) {
				switch what := reflect.TypeOf(Release{}).Field(f).Name; {
				case what == "Name":
				case reflect.DeepEqual(here[f], next[f]) && !reflect.DeepEqual(got, here[f]):
					t.Fatalf("%s: %s is %v, and %v in the releases around it", name, what, got, here[f])
				case reflect.DeepEqual(got, here[f]) && has[f] && !reflect.DeepEqual(here[f], next[f]):
					t.Fatalf("%s: %s went back to %v", name, what, got)
				case !reflect.DeepEqual(got, here[f]) && !reflect.DeepEqual(got, next[f]):
					t.Fatalf("%s: %s is %v, between %v and %v", name, what, got, here[f], next[f])
				case !reflect.DeepEqual(got, here[f]) && !has[f]:
					has[f], taken = true, taken+1
				}
			}
		}
	}
	if taken < 10 {
		t.Fatalf("nightlies take %d things before their next release", taken)
	}
	for _, name := range []string{"v0.5.2", "v0.5.22+", "v0.5.22+20261341", "+20261021", "v0.5.22+20261021+1"} {
		if _, err := ReleaseOf(name); err == nil || !strings.Contains(fmt.Sprint(err), BuildKey) {
			t.Errorf("%q: %v", name, err)
		}
	}
}
