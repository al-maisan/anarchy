// SPDX-License-Identifier: AGPL-3.0-or-later

package slotenc

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"testing"
	"time"
)

// The shared vectors (made by package slots from real slot lists) expand to
// their IDs, and every ID is found by Has.
func TestVectors(t *testing.T) {
	b, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vs []struct {
		Name    string   `json:"name"`
		Encoded Encoded  `json:"encoded"`
		IDs     []string `json:"ids"`
	}
	if err := json.Unmarshal(b, &vs); err != nil || len(vs) < 3 {
		t.Fatalf("%v %d", err, len(vs))
	}
	for _, v := range vs {
		got, err := v.Encoded.Expand()
		if err != nil || !reflect.DeepEqual(got, v.IDs) {
			t.Errorf("%s: %v %v", v.Name, got, err)
		}
		for _, id := range v.IDs {
			if !v.Encoded.Has(id) {
				t.Errorf("%s: Has(%s) = false", v.Name, id)
			}
		}
	}
}

func TestHas(t *testing.T) {
	base := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	e := Encode([]time.Time{base, base.Add(30 * time.Minute), base.Add(3 * time.Hour)}, 30*time.Minute)
	for id, want := range map[string]bool{
		"2026-12-21T08:00Z/30":  true,
		"2026-12-21T08:30Z/30":  true,
		"2026-12-21T11:00Z/30":  true,
		"2026-12-21T09:00Z/30":  false, // between the runs
		"2026-12-21T08:15Z/30":  false, // not on the grid
		"2026-12-21T08:00Z/45":  false, // other length
		"2026-12-21T07:30Z/30":  false, // before the base
		"2026-12-21T11:30Z/30":  false, // after the last
		"2026-12-21T8:00Z/30":   false,
		"2026-12-21T08:00Z/030": false,
		"2026-02-30T08:00Z/30":  false,
		"":                      false,
	} {
		if got := e.Has(id); got != want {
			t.Errorf("Has(%q) = %v, want %v", id, got, want)
		}
	}
	if (Encoded{}).Has("2026-12-21T08:00Z/30") {
		t.Error("empty list has a slot")
	}
}

func TestExpandRefuses(t *testing.T) {
	for name, e := range map[string]Encoded{
		"bad base":   {Base: "x", Len: 30, Runs: [][2]int32{{0, 1}}},
		"bad len":    {Base: "2026-12-21T08:00Z", Len: 5, Runs: [][2]int32{{0, 1}}},
		"long len":   {Base: "2026-12-21T08:00Z", Len: 241, Runs: [][2]int32{{0, 1}}},
		"decreasing": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{60, 1}, {30, 1}}},
		"zero count": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{0, 0}}},
		"too many":   {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{0, maxExpand + 1}}},
		// Sums that would overflow int: the count over two runs, a huge
		// count alone, the end of a run, an offset past the horizon.
		"too many in sum": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{0, maxExpand}, {4800000, math.MaxInt32}}},
		"wrapping sum":    {Base: "2026-12-21T08:00Z", Len: 10, Runs: [][2]int32{{0, maxExpand}, {maxOffset, math.MaxInt32}}},
		"one more in sum": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{0, maxExpand / 2}, {maxOffset, maxExpand/2 + 1}}},
		"huge count":      {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{0, math.MaxInt32}}},
		"huge end":        {Base: "2026-12-21T08:00Z", Len: 240, Runs: [][2]int32{{math.MaxInt32 - 10, 2}, {0, 1}}},
		"far offset":      {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{maxOffset + 1, 1}}},
		"far last start":  {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{maxOffset - 29, 2}}},
		"negative offset": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int32{{math.MinInt32, 1}}},
	} {
		// check first: a list it lets through could expand for ever.
		if _, err := e.check(); err == nil {
			t.Errorf("%s: check passed", name)
			continue
		}
		if _, err := e.Expand(); err == nil || err.Error() != "slots: runs not increasing or too many slots" && err.Error() != "slots: bad base or length" {
			t.Errorf("%s: %v", name, err)
		}
		// Has answers no for every slot of a refused list, also for one
		// that a wrapped sum would let through.
		for _, id := range []string{"2026-12-21T08:00Z/30", "2026-12-21T08:00Z/240", "2026-12-21T08:30Z/30"} {
			if e.Has(id) {
				t.Errorf("%s: Has(%s)", name, id)
			}
		}
	}
	// The bounds themselves are allowed: maxExpand slots over two runs,
	// the last slot starting at maxOffset.
	e := Encoded{Base: "2026-12-21T08:00Z", Len: 10, Runs: [][2]int32{{0, maxExpand / 2}, {maxOffset - (maxExpand/2-1)*10, maxExpand / 2}}}
	if ids, err := e.Expand(); err != nil || len(ids) != maxExpand || !e.Has(ids[maxExpand-1]) {
		t.Fatalf("bounds: %d %v", len(ids), err)
	}
}

// Parse takes only the canonical slot ID.
func TestParse(t *testing.T) {
	if s, l, ok := Parse("2026-12-21T08:30Z/45"); !ok || !s.Equal(time.Date(2026, 12, 21, 8, 30, 0, 0, time.UTC)) || l != 45*time.Minute {
		t.Errorf("good ID: %v %v %v", s, l, ok)
	}
	for _, bad := range []string{"", "2026-12-21T08:30Z/045", "2026-12-21T08:30Z/5", "2026-12-21T08:30Z/1000", "2026-12-21T08:30:00Z/30",
		"2026-12-21T25:30Z/30", "2026-02-30T08:30Z/30", "2026-12-21T08:30+01:00/30", "2026-12-21T08:30Z/30\n", " 2026-12-21T08:30Z/30"} {
		if _, _, ok := Parse(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

// Runs are 32-bit (design 3.4, memory): a pushed value outside that range
// is refused when decoded, never wrapped.
func TestRunsOutOfRange(t *testing.T) {
	for _, v := range []string{"2147483648", "-2147483649", "1e3", "1.5"} {
		var e Encoded
		if err := json.Unmarshal([]byte(`{"base":"2026-12-21T08:00Z","len":30,"runs":[[`+v+`,1]]}`), &e); err == nil {
			t.Errorf("%s decoded as %v", v, e.Runs)
		}
	}
	var e Encoded
	if err := json.Unmarshal([]byte(`{"base":"2026-12-21T08:00Z","len":30,"runs":[[2147483647,1]]}`), &e); err != nil || e.Runs[0][0] != math.MaxInt32 {
		t.Fatalf("%v %v", e.Runs, err)
	}
	if _, err := e.Expand(); err == nil {
		t.Error("an offset past maxOffset expanded")
	}
}
