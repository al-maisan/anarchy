// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
)

// shared is core's state that belongs to no tenant (design 3.18): the
// "never mail me again" list (keyed hashes, never reset) and the
// service-wide count of confirm mails per address (keyed hashes, reset
// every UTC day). It implements booking.Guard.
type shared struct {
	dir     string
	key     *keys.NoMail
	cap     int // service-wide confirm mails per address per day
	nomail  map[string]bool
	day     string
	counts  map[string]int
	changed bool // counts not yet written
}

var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

type nomailFile struct {
	Hashes []string `json:"hashes"`
}

type addrDayFile struct {
	Day    string         `json:"day"`
	Counts map[string]int `json:"counts"`
}

func decodeStrict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// loadShared reads both files; a missing file is empty, a malformed one
// stops the run (core never mails on a list it cannot read).
func loadShared(dir string, key *keys.NoMail, addrCap int, now time.Time) (*shared, error) {
	nomail, err := readNoMail(dir)
	if err != nil {
		return nil, err
	}
	s := &shared{dir: dir, key: key, cap: addrCap, nomail: nomail, day: utcDay(now), counts: map[string]int{}}
	switch b, err := core.ReadAddrDay(dir); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var f addrDayFile
		if decodeStrict(b, &f) != nil {
			return nil, errors.New("addr-day.json is malformed")
		}
		for h, n := range f.Counts {
			if !hashRe.MatchString(h) || n < 1 {
				return nil, errors.New("addr-day.json is malformed")
			}
		}
		if f.Day == s.day { // another day: the counts start again
			s.counts = f.Counts
		}
	}
	return s, nil
}

func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// Blocked: the address is on the never-mail list.
func (s *shared) Blocked(addr string) bool { return s.nomail[s.key.ListHash(addr)] }

// NoMail adds the address of a valid never-mail token to the list and
// writes it durably before the entry's copy is deleted.
func (s *shared) NoMail(token string) (bool, error) {
	h, ok := s.key.VerifyToken(token)
	if !ok {
		return false, nil
	}
	if s.nomail[h] {
		return true, nil
	}
	s.nomail[h] = true
	if err := writeNoMail(s.dir, s.nomail); err != nil {
		delete(s.nomail, h)
		return false, err
	}
	return true, nil
}

// RemoveNoMail takes addr off the never-mail list (`anarchy nomail
// --remove`, design 3.18): its keyed hash, so every spelling of addr.
// False: addr was not on the list, and nothing was written. The caller
// holds core's lock.
func RemoveNoMail(dir string, key *keys.NoMail, addr string) (bool, error) {
	set, err := readNoMail(dir)
	if err != nil {
		return false, err
	}
	h := key.ListHash(addr)
	if !set[h] {
		return false, nil
	}
	delete(set, h)
	return true, writeNoMail(dir, set)
}

// readNoMail reads the never-mail list; a missing file is empty, a
// malformed one an error.
func readNoMail(dir string) (map[string]bool, error) {
	set := map[string]bool{}
	switch b, err := core.ReadNoMailList(dir); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		var f nomailFile
		if decodeStrict(b, &f) != nil {
			return nil, errors.New("nomail.json is malformed")
		}
		for _, h := range f.Hashes {
			if !hashRe.MatchString(h) {
				return nil, errors.New("nomail.json is malformed")
			}
			set[h] = true
		}
	}
	return set, nil
}

// writeNoMail writes the list durably, sorted; over the file cap it
// writes nothing and returns booking.ErrNoMailFull.
func writeNoMail(dir string, set map[string]bool) error {
	hs := make([]string, 0, len(set))
	for h := range set {
		hs = append(hs, h)
	}
	sort.Strings(hs)
	b, err := json.Marshal(nomailFile{Hashes: hs})
	if err != nil {
		return err
	}
	if len(b) > core.MaxNoMailList {
		return booking.ErrNoMailFull
	}
	return core.WriteNoMailList(dir, b)
}

// AddressAllowed: one more confirm mail to the address fits the
// service-wide cap of the day, and the day's file has room for it.
func (s *shared) AddressAllowed(addr string) bool {
	n, ok := s.counts[s.key.AddrCountKey(addr)]
	return n < s.cap && (ok || len(s.counts) < maxAddrEntries)
}

// maxAddrEntries keeps addr-day.json below its cap: an entry is at most
// 64 hex digits, its count and JSON punctuation.
const maxAddrEntries = core.MaxAddrDay / 80

// AddressCounted counts one confirm mail to the address; the count is
// written by flush at the end of the send phase (a crash in between
// loses at most that phase's counts).
func (s *shared) AddressCounted(addr string, at time.Time) {
	if d := utcDay(at); d != s.day {
		s.day, s.counts = d, map[string]int{}
	}
	s.counts[s.key.AddrCountKey(addr)]++
	s.changed = true
}

// flush writes the day's counts if they changed.
func (s *shared) flush() error {
	if !s.changed {
		return nil
	}
	b, err := json.Marshal(addrDayFile{Day: s.day, Counts: s.counts})
	if err != nil {
		return err
	}
	if err := core.WriteAddrDay(s.dir, b); err != nil {
		return fmt.Errorf("address count: %w", err)
	}
	s.changed = false
	return nil
}
