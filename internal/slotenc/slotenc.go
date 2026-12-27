// SPDX-License-Identifier: AGPL-3.0-or-later

// Package slotenc is the slot ID and the compact run encoding of slot lists
// (design 3.5). It has no other dependency, so anarchy-api can use it
// without pulling in the CalDAV code.
package slotenc

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// ID is the slot ID: the UTC start to the minute and the length in minutes.
func ID(start time.Time, slot time.Duration) string {
	return fmt.Sprintf("%s/%d", start.UTC().Format("2006-01-02T15:04Z"), int(slot/time.Minute))
}

// Encoded is the compact form of a slot list (design 3.5): runs of
// consecutive slots, each [first start in minutes after Base, count];
// slots in a run follow each other by Len minutes.
type Encoded struct {
	Base string     `json:"base"` // "2006-01-02T15:04Z"; empty when there are no slots
	Len  int        `json:"len"`
	Runs [][2]int32 `json:"runs"` // 32 bits: half the memory in the api (design 3.4); sums are done in int
}

// Encode turns sorted slot starts into runs.
func Encode(starts []time.Time, slot time.Duration) Encoded {
	e := Encoded{Len: int(slot / time.Minute), Runs: [][2]int32{}}
	if len(starts) == 0 {
		return e
	}
	base := starts[0].UTC()
	e.Base = base.Format("2006-01-02T15:04Z")
	for i, s := range starts {
		off := int(s.Sub(base) / time.Minute)
		if n := len(e.Runs); n > 0 && i > 0 && s.Sub(starts[i-1]) == slot {
			e.Runs[n-1][1]++
			continue
		}
		e.Runs = append(e.Runs, [2]int32{int32(off), 1}) // off: at most the horizon (365 days) in minutes
	}
	return e
}

// maxExpand caps how many slots an Encoded may expand to (the settings
// check keeps real lists far below, design 3.20).
const maxExpand = 20000

// maxOffset caps every slot start in minutes after Base: Base is the first
// slot and the horizon is at most 365 days (design 3.20).
const maxOffset = 400 * 24 * 60

// check refuses a bad base or length and runs that are not increasing or
// out of bounds. Each run is bounded before any sum uses it, so no sum can
// overflow (a pushed list is untrusted input to the api).
func (e Encoded) check() (time.Time, error) {
	base, err := time.Parse("2006-01-02T15:04Z", e.Base)
	if err != nil || e.Len < 10 || e.Len > 240 {
		return time.Time{}, errors.New("slots: bad base or length")
	}
	n, last := 0, -1
	for _, r32 := range e.Runs {
		r := [2]int{int(r32[0]), int(r32[1])}
		if r[0] <= last || r[0] > maxOffset || r[1] < 1 || r[1] > maxExpand-n {
			return time.Time{}, errors.New("slots: runs not increasing or too many slots")
		}
		n += r[1]
		last = r[0] + (r[1]-1)*e.Len
		if last > maxOffset {
			return time.Time{}, errors.New("slots: runs not increasing or too many slots")
		}
	}
	return base, nil
}

// Expand turns runs back into slot IDs; it is the reference for the web
// app's expansion (shared test vectors in testdata/vectors.json).
func (e Encoded) Expand() ([]string, error) {
	if len(e.Runs) == 0 {
		return []string{}, nil
	}
	base, err := e.check()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range e.Runs {
		for k := 0; k < int(r[1]); k++ {
			out = append(out, ID(base.Add(time.Duration(int(r[0])+k*e.Len)*time.Minute), time.Duration(e.Len)*time.Minute))
		}
	}
	return out, nil
}

// MarshalJSON keeps runs as an empty array, not null.
func (e Encoded) MarshalJSON() ([]byte, error) {
	type plain Encoded
	if e.Runs == nil {
		e.Runs = [][2]int32{}
	}
	return json.Marshal(plain(e))
}

// Has reports whether the slot ID id is one of the encoded slots, without
// expanding the list.
func (e Encoded) Has(id string) bool {
	start, slot, ok := Parse(id)
	base, err := e.check()
	if !ok || err != nil || int(slot/time.Minute) != e.Len {
		return false
	}
	off := int(start.Sub(base) / time.Minute)
	for _, r32 := range e.Runs {
		r := [2]int{int(r32[0]), int(r32[1])}
		if off >= r[0] && off < r[0]+r[1]*e.Len && (off-r[0])%e.Len == 0 {
			return true
		}
	}
	return false
}

// Parse reads a slot ID: its UTC start and its length. Only the one
// canonical form is accepted (ID(start, slot) == id).
func Parse(id string) (time.Time, time.Duration, bool) {
	m := idRe.FindStringSubmatch(id)
	if m == nil {
		return time.Time{}, 0, false
	}
	start, err1 := time.Parse("2006-01-02T15:04Z", m[1])
	n, err2 := strconv.Atoi(m[2])
	slot := time.Duration(n) * time.Minute
	if err1 != nil || err2 != nil || ID(start, slot) != id {
		return time.Time{}, 0, false
	}
	return start, slot, true
}

var idRe = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}Z)/([1-9][0-9]{1,2})$`)
