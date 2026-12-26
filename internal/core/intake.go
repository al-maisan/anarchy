// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/syncapi"
)

// Intake caps (design 3.9, 3.12): core keeps its own bounds whatever the
// api sends.
const (
	seenFor        = 48 * time.Hour      // a hash seen is dropped this long
	unusableFor    = 30 * 24 * time.Hour // the unusable log keeps this long
	maxIncoming    = 5000                // copies waiting in incoming/
	maxPerTenant   = 200                 // copies of one tenant waiting
	maxTenantDay   = 2000                // entries taken in per tenant per day
	maxDay         = 20000               // and in all
	maxSeen        = 50000
	maxUnusable    = 10000 // lines
	maxUnusableLog = 1 << 20
	maxSeenFile    = 4 << 20
	maxDayFile     = 64 << 10 // intake-day.json
)

// Source is the sync API as intake needs it (syncapi.Client).
type Source interface {
	Inbox(ctx context.Context, max int) ([]syncapi.Pulled, error)
	Ack(ctx context.Context, hashes []string) error
}

// Intake moves inbox entries into core's own copies (design 3.5): each
// entry is checked (format, tenant), written to incoming/<hash>.json and
// only then acknowledged. A repeat of a hash seen in the last 2 days is
// acknowledged without a copy. An unusable entry goes to the unusable log
// (kind and hash only, never its content) and is acknowledged too.
type Intake struct {
	dir      string // <state>/incoming
	stateDir string
	known    func(tenant string) bool
	now      func() time.Time
}

// NewIntake prepares the directories. known must report whether a tenant
// is in the tenant list (tenants.list), including a tenant whose settings
// file failed to load: that page is only switched off (design 3.18), its
// entries wait. Copies of a tenant for which known is false are dropped for
// good (they are already acknowledged), so known must never be narrower.
func NewIntake(stateDir string, known func(string) bool, now func() time.Time) (*Intake, error) {
	dir := filepath.Join(stateDir, "incoming")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Intake{dir: dir, stateDir: stateDir, known: known, now: now}, nil
}

// Pending is one copy waiting in incoming/.
type Pending struct {
	Hash  string
	Entry *syncapi.Entry
	At    time.Time // when core took it in (its copy's write time)
}

// PullStats counts what a pull did (counts only, for status and alerts).
type PullStats struct {
	Added    int // new copies
	Unusable int // to the unusable log
	OverCap  int // dropped: a tenant's or the total daily cap was reached (alert)
}

// Pull pulls until the inbox is empty, the context ends, or incoming/ is
// full (in all, or for one tenant: those entries stay in the api).
func (in *Intake) Pull(ctx context.Context, src Source) (PullStats, error) {
	var st PullStats
	seen, err := in.loadSeen()
	if err != nil {
		return st, err
	}
	copies, perTenant, err := in.count()
	if err != nil {
		return st, err
	}
	day, err := in.loadDay()
	if err != nil {
		return st, err
	}
	var lines []string
	for ctx.Err() == nil && copies < maxIncoming {
		got, err := src.Inbox(ctx, syncapi.MaxEntries)
		if err != nil {
			return st, err
		}
		if len(got) == 0 {
			break
		}
		var ack []string
		for _, p := range got {
			if seen[p.Hash] != 0 { // a transport repeat of a submission we have
				ack = append(ack, p.Hash)
				continue
			}
			e, perr := syncapi.ParseEntry(p.Bytes)
			switch {
			case errors.Is(perr, syncapi.ErrUnknownFormat):
				lines = append(lines, in.line("unknown_format", p.Hash))
				st.Unusable++
			case perr != nil:
				lines = append(lines, in.line("malformed", p.Hash))
				st.Unusable++
			case !in.known(e.Tenant):
				lines = append(lines, in.line("unknown_tenant", p.Hash))
				st.Unusable++
			case copies >= maxIncoming || perTenant[e.Tenant] >= maxPerTenant:
				continue // not acked: it stays in the api for a later run
			case day.Total >= maxDay || day.Tenant[e.Tenant] >= maxTenantDay:
				lines = append(lines, in.line("over_cap", p.Hash))
				st.OverCap++
			default:
				if err := writeAtomic(in.dir, p.Hash+".json", p.Bytes); err != nil {
					return st, err
				}
				copies++
				perTenant[e.Tenant]++
				day.Total++
				day.Tenant[e.Tenant]++
				st.Added++
			}
			seen[p.Hash] = in.now().UnixMilli()
			ack = append(ack, p.Hash)
		}
		if err := in.saveSeen(seen); err != nil {
			return st, err
		}
		if err := in.saveDay(day); err != nil {
			return st, err
		}
		if err := in.appendUnusable(lines); err != nil {
			return st, err
		}
		lines = nil
		if len(ack) == 0 {
			break // nothing taken (every entry waits for room): asking again gives the same
		}
		// Only after the copies, the seen list and the counts are durable.
		if err := src.Ack(ctx, ack); err != nil {
			return st, err
		}
		if len(got) < syncapi.MaxEntries {
			break
		}
	}
	return st, nil
}

// count gives the copies waiting in incoming/, in all and per tenant.
func (in *Intake) count() (int, map[string]int, error) {
	w, _, err := in.read()
	if err != nil {
		return 0, nil, err
	}
	n, per := 0, map[string]int{}
	for t, ps := range w {
		n += len(ps)
		per[t] = len(ps)
	}
	return n, per, nil
}

// Waiting returns the copies in incoming/, by tenant, oldest first. A copy
// whose bytes do not match its hash or do not parse is damaged: it goes to
// the unusable log and is removed. A copy of a tenant that left the set
// goes there too (unknown_tenant) and is removed. A copy that cannot be read
// (an I/O or permission error) is kept and only counted: the entry is
// already acknowledged, so deleting it would lose the request. A copy that
// should go but cannot be removed is counted the same way and gets its
// line in the unusable log when the removal works: no new line in every
// run. Core prints the count ("incoming: N copies cannot be read or
// removed"); there is no alert kind for it (design 3.14).
func (in *Intake) Waiting() (map[string][]Pending, int, error) {
	w, unreadable, err := in.read()
	if err != nil {
		return nil, 0, err
	}
	var lines []string
	for t, ps := range w {
		if in.known(t) {
			continue
		}
		for _, p := range ps {
			if os.Remove(filepath.Join(in.dir, p.Hash+".json")) != nil {
				unreadable++
				continue
			}
			lines = append(lines, in.line("unknown_tenant", p.Hash))
		}
		delete(w, t)
	}
	return w, unreadable, in.appendUnusable(lines)
}

// read lists incoming/: the readable copies by tenant (oldest first) and the
// number of unreadable ones. Damaged copies are removed and logged here; one
// that cannot be removed counts as unreadable.
func (in *Intake) read() (map[string][]Pending, int, error) {
	es, err := os.ReadDir(in.dir)
	if err != nil {
		return nil, 0, err
	}
	type item struct {
		p   Pending
		mod time.Time
	}
	by := map[string][]item{}
	unreadable := 0
	var lines []string
	for _, e := range es {
		h, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || len(h) != 64 {
			continue
		}
		path := filepath.Join(in.dir, e.Name())
		info, err := e.Info()
		if err != nil {
			unreadable++
			continue
		}
		b, err := readCapped(path, syncapi.MaxEntry)
		if err != nil {
			unreadable++ // not read: keep it
			continue
		}
		en, perr := syncapi.ParseEntry(b)
		if syncapi.Hash(b) != h || perr != nil {
			if os.Remove(path) != nil {
				unreadable++
				continue
			}
			lines = append(lines, in.line("damaged_copy", h))
			continue
		}
		by[en.Tenant] = append(by[en.Tenant], item{Pending{h, en, info.ModTime()}, info.ModTime()})
	}
	out := map[string][]Pending{}
	for t, items := range by {
		sort.Slice(items, func(i, j int) bool { return items[i].mod.Before(items[j].mod) })
		for _, it := range items {
			out[t] = append(out[t], it.p)
		}
	}
	return out, unreadable, in.appendUnusable(lines)
}

// Done deletes a copy; call it only after the state it led to is written.
func (in *Intake) Done(hash string) error {
	if len(hash) != 64 {
		return errors.New("not a hash")
	}
	if err := os.Remove(filepath.Join(in.dir, hash+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(in.dir)
}

// dayCount counts today's intake (UTC day), for the daily caps.
type dayCount struct {
	Day    string         `json:"day"`
	Total  int            `json:"total"`
	Tenant map[string]int `json:"tenant"`
}

func (in *Intake) loadDay() (*dayCount, error) {
	today := in.now().UTC().Format("2006-01-02")
	fresh := &dayCount{Day: today, Tenant: map[string]int{}}
	b, err := readCapped(filepath.Join(in.stateDir, "intake-day.json"), maxDayFile)
	if errors.Is(err, os.ErrNotExist) {
		return fresh, nil
	}
	if err != nil {
		return nil, err
	}
	var d dayCount
	if err := json.Unmarshal(b, &d); err != nil || d.Tenant == nil {
		return nil, errors.New("intake-day.json is malformed")
	}
	if d.Day != today {
		return fresh, nil
	}
	return &d, nil
}

func (in *Intake) saveDay(d *dayCount) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return writeAtomic(in.stateDir, "intake-day.json", b)
}

// seen hashes: hash → when first seen (ms), pruned after seenFor.
func (in *Intake) loadSeen() (map[string]int64, error) {
	b, err := readCapped(filepath.Join(in.stateDir, "seen.json"), maxSeenFile)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]int64{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, errors.New("seen.json is malformed")
	}
	cut := in.now().Add(-seenFor).UnixMilli()
	for h, t := range m {
		if t < cut {
			delete(m, h)
		}
	}
	return m, nil
}

func (in *Intake) saveSeen(m map[string]int64) error {
	if len(m) > maxSeen { // keep the newest
		type kv struct {
			h string
			t int64
		}
		all := make([]kv, 0, len(m))
		for h, t := range m {
			all = append(all, kv{h, t})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t > all[j].t })
		m = map[string]int64{}
		for _, x := range all[:maxSeen] {
			m[x.h] = x.t
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomic(in.stateDir, "seen.json", b)
}

// line is one unusable-log line: "<UTC time> <kind> <hash>". It holds no
// entry content (that may be guest data).
func (in *Intake) line(kind, hash string) string {
	return in.now().UTC().Format(time.RFC3339) + " " + kind + " " + hash
}

// appendUnusable adds lines to the unusable log in one write, keeping 30
// days and at most maxUnusable lines.
func (in *Intake) appendUnusable(add []string) error {
	if len(add) == 0 {
		return nil
	}
	return in.rewriteUnusable(add, false)
}

// PruneUnusable drops the lines older than 30 days from the unusable log
// (design 3.5 step 7), also on a quiet system where nothing new is added.
// It writes only when a line goes.
func (in *Intake) PruneUnusable() error { return in.rewriteUnusable(nil, true) }

func (in *Intake) rewriteUnusable(add []string, onlyIfDropped bool) error {
	path := filepath.Join(in.stateDir, "unusable.log")
	b, err := readCapped(path, maxUnusableLog)
	if errors.Is(err, os.ErrNotExist) && onlyIfDropped {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cut := in.now().Add(-unusableFor)
	var keep []string
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, l := range lines {
		if t, err := time.Parse(time.RFC3339, strings.SplitN(l, " ", 2)[0]); err == nil && t.After(cut) {
			keep = append(keep, l)
		}
	}
	if onlyIfDropped && (len(keep) == len(lines) || len(b) == 0) {
		return nil
	}
	keep = append(keep, add...)
	if len(keep) > maxUnusable {
		keep = keep[len(keep)-maxUnusable:]
	}
	out := []byte{}
	if len(keep) > 0 {
		out = []byte(strings.Join(keep, "\n") + "\n")
	}
	return writeAtomic(in.stateDir, "unusable.log", out)
}
