// SPDX-License-Identifier: AGPL-3.0-or-later

package slotenc

import (
	"encoding/json"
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
		"bad base":   {Base: "x", Len: 30, Runs: [][2]int{{0, 1}}},
		"bad len":    {Base: "2026-12-21T08:00Z", Len: 5, Runs: [][2]int{{0, 1}}},
		"decreasing": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int{{60, 1}, {30, 1}}},
		"zero count": {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int{{0, 0}}},
		"too many":   {Base: "2026-12-21T08:00Z", Len: 30, Runs: [][2]int{{0, maxExpand + 1}}},
	} {
		if _, err := e.Expand(); err == nil {
			t.Errorf("%s: expanded", name)
		}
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
