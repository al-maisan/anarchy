// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/syncapi"
)

const (
	anna = "anna-k7q2x9"
	uuid = "0f8fad5b-d9cb-469f-a165-70867728950e"
)

func TestLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "lock")
	unlock, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	unlock()
	u2, err := Lock(p)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	u2()
}

func TestRequestStore(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir, anna)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(&Request{ID: uuid, Epoch: 2, State: "new", IntakeMS: 5}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Load(uuid)
	if err != nil || r.Epoch != 2 || r.State != "new" || r.StateVersion != StateVersion {
		t.Fatalf("%+v %v", r, err)
	}
	path := filepath.Join(dir, "tenants", anna, "requests", uuid+".json")
	for name, c := range map[string]struct {
		body string
		want error
	}{
		"newer version": {`{"state_version":3,"id":"` + uuid + `","epoch":1,"state":"new","intake_ms":1}`, ErrNewerState},
		"older version": {`{"state_version":0,"id":"` + uuid + `","epoch":1,"state":"new","intake_ms":1}`, nil},
		"version 1":     {`{"state_version":1,"id":"` + uuid + `","epoch":1,"state":"new","intake_ms":1}`, nil},
		"other id":      {`{"state_version":2,"id":"1f8fad5b-d9cb-469f-a165-70867728950e","epoch":1,"state":"new","intake_ms":1}`, nil},
		"unknown field": {`{"state_version":2,"id":"` + uuid + `","epoch":1,"state":"new","intake_ms":1,"x":1}`, nil},
		"malformed":     {`{`, nil},
	} {
		os.WriteFile(path, []byte(c.body), 0o600)
		_, err := s.Load(uuid)
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v", name, err)
		}
		if strings.HasPrefix(name, "older") || name == "version 1" {
			if !strings.Contains(err.Error(), "run `anarchy migrate`") {
				t.Errorf("%s: %v, want the migrate hint", name, err)
			}
		}
	}
	os.WriteFile(filepath.Join(dir, "tenants", anna, "requests", "notes.txt"), []byte("x"), 0o600)
	if ids, _ := s.IDs(); len(ids) != 1 || ids[0] != uuid {
		t.Errorf("IDs: %v", ids)
	}
	if _, err := OpenStore(dir, "../x"); err == nil {
		t.Error("bad tenant name accepted")
	}
	if err := s.Save(&Request{ID: "x"}); err == nil {
		t.Error("bad ID saved")
	}
	if err := s.Save(&Request{ID: uuid, StateVersion: 7}); err == nil {
		t.Error("foreign state version saved")
	}
}

// fakeAPI is an inbox that keeps entries until they are acked; ackFail
// makes the next acks fail (a crash or a lost connection before the ack).
type fakeAPI struct {
	entries [][]byte
	acked   []string
	ackFail int
	pullErr int
	calls   int
}

func (f *fakeAPI) Inbox(_ context.Context, max int) ([]syncapi.Pulled, error) {
	f.calls++
	if f.pullErr > 0 {
		f.pullErr--
		return nil, errors.New("down")
	}
	var out []syncapi.Pulled
	for _, e := range f.entries {
		if len(out) < max {
			out = append(out, syncapi.Pulled{Hash: syncapi.Hash(e), Bytes: e})
		}
	}
	return out, nil
}

func (f *fakeAPI) Ack(_ context.Context, hs []string) error {
	if f.ackFail > 0 {
		f.ackFail--
		return errors.New("lost")
	}
	del := map[string]bool{}
	for _, h := range hs {
		del[h] = true
	}
	kept := f.entries[:0]
	for _, e := range f.entries {
		if !del[syncapi.Hash(e)] {
			kept = append(kept, e)
		}
	}
	f.entries = kept
	f.acked = append(f.acked, hs...)
	return nil
}

func entry(t *testing.T, tenant, name string) []byte {
	t.Helper()
	n, _ := syncapi.NewNonce()
	b, err := (&syncapi.Entry{Type: "book", Tenant: tenant, Nonce: n, ID: uuid, Slot: "2026-12-21T09:00Z/30", Name: name, Email: "g@example.org"}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newIntake(t *testing.T) (*Intake, string) {
	dir := t.TempDir()
	in, err := NewIntake(dir, func(n string) bool { return n == anna }, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return in, dir
}

func TestIntakeTwice(t *testing.T) {
	in, dir := newIntake(t)
	e := entry(t, anna, "G")
	api := &fakeAPI{entries: [][]byte{e}, ackFail: 1}
	// Crash before the ack: the copy is durable, the api still has it.
	if _, err := in.Pull(context.Background(), api); err == nil {
		t.Fatal("ack failure not reported")
	}
	// The next run pulls it again: seen, so acked without a second copy.
	if st, err := in.Pull(context.Background(), api); err != nil || st.Added != 0 {
		t.Fatalf("second pull: %+v %v", st, err)
	}
	// A crash before even the seen list was written: the copy is written
	// again under the same name, still one copy.
	os.Remove(filepath.Join(dir, "seen.json"))
	api.entries = [][]byte{e}
	in.Pull(context.Background(), api)
	w, _, _ := in.Waiting()
	if len(w[anna]) != 1 || len(api.entries) != 0 {
		t.Fatalf("waiting %d, left in api %d", len(w[anna]), len(api.entries))
	}
	if at := w[anna][0].At; time.Since(at) > time.Minute || time.Until(at) > time.Minute {
		t.Errorf("intake time %v", at)
	}
	if err := in.Done(w[anna][0].Hash); err != nil {
		t.Fatal(err)
	}
	if w, _, _ := in.Waiting(); len(w[anna]) != 0 {
		t.Error("copy not deleted")
	}
	// A lost ack after the copy was applied: the entry comes again and is
	// dropped as seen (within 2 days).
	api.entries = [][]byte{e}
	if st, _ := in.Pull(context.Background(), api); st.Added != 0 {
		t.Error("an applied entry was taken in twice")
	}
}

// A seen hash is forgotten after 2 days: the same bytes then count as new.
func TestSeenExpires(t *testing.T) {
	in, dir := newIntake(t)
	e := entry(t, anna, "G")
	old := time.Now().Add(-seenFor - time.Hour).UnixMilli()
	os.WriteFile(filepath.Join(dir, "seen.json"), []byte(`{"`+syncapi.Hash(e)+`":`+strconv.FormatInt(old, 10)+`}`), 0o600)
	if st, _ := in.Pull(context.Background(), &fakeAPI{entries: [][]byte{e}}); st.Added != 1 {
		t.Errorf("an entry seen 2 days ago: %d new copies, want 1", st.Added)
	}
}

// writeAtomic that cannot finish returns the failing step's error, leaves
// what was there untouched and no temp file behind.
func TestWriteAtomicFails(t *testing.T) {
	dir := t.TempDir()
	if err := writeAtomic(dir, "a.json", []byte("one")); err != nil {
		t.Fatal(err)
	}
	// The rename fails: a directory that is not empty sits at the name.
	if err := os.MkdirAll(filepath.Join(dir, "b.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(dir, "b.json", []byte("two")); err == nil {
		t.Error("a write over a directory: no error")
	}
	// The temp file cannot be made.
	if err := writeAtomic(filepath.Join(dir, "missing"), "c.json", nil); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a write into a missing directory: %v", err)
	}
	es, _ := os.ReadDir(dir)
	if len(es) != 2 {
		t.Errorf("want a.json and b.json only, got %v", es)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.json")); string(b) != "one" {
		t.Errorf("a.json: %q", b)
	}
}

func TestUnusable(t *testing.T) {
	in, dir := newIntake(t)
	bad := strings.Replace(string(entry(t, anna, "Secretname")), `"v":"1"`, `"v":"9"`, 1)
	api := &fakeAPI{entries: [][]byte{entry(t, "zzz-other", "Othername"), []byte(bad), []byte(`{"v":"1"}`)}}
	if st, err := in.Pull(context.Background(), api); err != nil || st.Added != 0 || st.Unusable != 3 {
		t.Fatalf("%+v %v", st, err)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "unusable.log"))
	for _, kind := range []string{"unknown_tenant", "unknown_format", "malformed"} {
		if !strings.Contains(string(log), " "+kind+" ") {
			t.Errorf("no %s line in %q", kind, log)
		}
	}
	if strings.Contains(string(log), "name") || strings.Contains(string(log), "example.org") {
		t.Errorf("guest data in the unusable log: %q", log)
	}
	if len(api.entries) != 0 {
		t.Error("unusable entries not acked")
	}
	// A damaged copy in incoming/ goes to the log too and is removed.
	os.WriteFile(filepath.Join(dir, "incoming", strings.Repeat("a", 64)+".json"), []byte("{}"), 0o600)
	if w, _, _ := in.Waiting(); len(w) != 0 {
		t.Errorf("damaged copy delivered: %v", w)
	}
	log, _ = os.ReadFile(filepath.Join(dir, "unusable.log"))
	if !strings.Contains(string(log), " damaged_copy ") {
		t.Error("damaged copy not logged")
	}
}

// A copy that has to go but cannot be removed is counted and not logged:
// else every run would add its line to the unusable log again. Once the
// removal works it gets its one line.
func TestWaitingCountsUnremovable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	dir := t.TempDir()
	tenants := map[string]bool{anna: true, "bob-a1b2c3": true}
	in, _ := NewIntake(dir, func(n string) bool { return tenants[n] }, time.Now)
	in.Pull(context.Background(), &fakeAPI{entries: [][]byte{entry(t, "bob-a1b2c3", "B")}})
	delete(tenants, "bob-a1b2c3") // bob left the set: his copy has to go
	incoming := filepath.Join(dir, "incoming")
	damaged := filepath.Join(incoming, strings.Repeat("a", 64)+".json")
	os.WriteFile(damaged, []byte("{}"), 0o600)
	os.Chmod(incoming, 0o500)
	t.Cleanup(func() { os.Chmod(incoming, 0o700) })
	for range 2 {
		w, unreadable, err := in.Waiting()
		if err != nil || unreadable != 2 || len(w) != 0 {
			t.Fatalf("copies that cannot be removed: %d unreadable, %v, %v; want 2 and none delivered", unreadable, w, err)
		}
	}
	if log, err := os.ReadFile(filepath.Join(dir, "unusable.log")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("logged before the removal worked: %q %v", log, err)
	}
	os.Chmod(incoming, 0o700)
	if w, unreadable, err := in.Waiting(); err != nil || unreadable != 0 || len(w) != 0 {
		t.Fatalf("after the removal works: %d %v %v", unreadable, w, err)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "unusable.log"))
	if strings.Count(string(log), " damaged_copy ") != 1 || strings.Count(string(log), " unknown_tenant ") != 1 || strings.Count(string(log), "\n") != 2 {
		t.Errorf("want one line per removed copy, got %q", log)
	}
	if es, _ := os.ReadDir(incoming); len(es) != 0 {
		t.Errorf("%d copies left", len(es))
	}
}

// A copy that cannot be read is kept (its entry is acked: deleting it
// would lose the request); a copy of a tenant that left the set is removed.
func TestWaitingKeepsUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads files of mode 0")
	}
	dir := t.TempDir()
	tenants := map[string]bool{anna: true, "bob-a1b2c3": true}
	in, _ := NewIntake(dir, func(n string) bool { return tenants[n] }, time.Now)
	in.Pull(context.Background(), &fakeAPI{entries: [][]byte{entry(t, anna, "A"), entry(t, "bob-a1b2c3", "B")}})
	w, _, _ := in.Waiting()
	path := filepath.Join(dir, "incoming", w[anna][0].Hash+".json")
	os.Chmod(path, 0)
	w, unreadable, err := in.Waiting()
	if err != nil || unreadable != 1 || len(w[anna]) != 0 {
		t.Fatalf("unreadable copy: %d %v %v", unreadable, w, err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Error("an unreadable copy was deleted")
	}
	os.Chmod(path, 0o600)
	delete(tenants, "bob-a1b2c3") // bob left the set
	w, _, _ = in.Waiting()
	if len(w["bob-a1b2c3"]) != 0 || len(w[anna]) != 1 {
		t.Errorf("after bob left: %v", w)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "unusable.log"))
	if !strings.Contains(string(log), " unknown_tenant ") {
		t.Error("left tenant's copy not logged")
	}
	if st, _ := in.Pull(context.Background(), &fakeAPI{}); st.Added != 0 {
		t.Error("pull of an empty inbox added copies")
	}
}

// The caps: copies of one tenant beyond maxPerTenant stay in the api (not
// acked); beyond the daily cap entries are dropped and counted.
func TestCaps(t *testing.T) {
	in, dir := newIntake(t)
	api := &fakeAPI{}
	for i := 0; i < maxPerTenant+5; i++ {
		api.entries = append(api.entries, entry(t, anna, "G"+strconv.Itoa(i)))
	}
	st, err := in.Pull(context.Background(), api)
	if err != nil || st.Added != maxPerTenant || len(api.entries) != 5 {
		t.Fatalf("per-tenant cap: %+v %v, %d left in the api", st, err, len(api.entries))
	}
	os.WriteFile(filepath.Join(dir, "intake-day.json"), []byte(`{"day":"`+time.Now().UTC().Format("2006-01-02")+`","total":0,"tenant":{"`+anna+`":`+strconv.Itoa(maxTenantDay)+`}}`), 0o600)
	w, _, _ := in.Waiting()
	for _, p := range w[anna] {
		in.Done(p.Hash)
	}
	st, _ = in.Pull(context.Background(), api)
	if st.OverCap != 5 || st.Added != 0 || len(api.entries) != 0 {
		t.Errorf("daily cap: %+v, %d left", st, len(api.entries))
	}
	log, _ := os.ReadFile(filepath.Join(dir, "unusable.log"))
	if strings.Count(string(log), " over_cap ") != 5 {
		t.Errorf("over_cap lines: %q", log)
	}
}

// Issue #75: a full page of entries that cannot be taken (the tenant is at
// maxPerTenant) ends the pull after one round instead of asking again
// until the deadline.
func TestPullNoSpin(t *testing.T) {
	in, _ := newIntake(t)
	api := &fakeAPI{}
	for i := 0; i < maxPerTenant; i++ {
		api.entries = append(api.entries, entry(t, anna, "G"+strconv.Itoa(i)))
	}
	if st, err := in.Pull(context.Background(), api); err != nil || st.Added != maxPerTenant {
		t.Fatalf("fill: %+v %v", st, err)
	}
	for i := 0; i < syncapi.MaxEntries; i++ {
		api.entries = append(api.entries, entry(t, anna, "H"+strconv.Itoa(i)))
	}
	api.calls = 0
	st, err := in.Pull(context.Background(), api)
	if err != nil || st.Added != 0 || api.calls != 1 || len(api.entries) != syncapi.MaxEntries {
		t.Errorf("%+v %v: %d inbox calls, %d left", st, err, api.calls, len(api.entries))
	}
}

// Issue #75: a slow api ends the push at its deadline (second 45), and no
// mail goes out after it.
func TestPushDeadline(t *testing.T) {
	in, _ := newIntake(t)
	sent := false
	p := Phases{Intake: in, Source: &fakeAPI{}, Order: func() []string { return nil },
		Turn: func(context.Context, string, []Pending) error { return nil },
		Push: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		Send: func(context.Context) error { sent = true; return nil }}
	begin := time.Now()
	r := Run(context.Background(), begin.Add(-PushUntil+300*time.Millisecond), p)
	if !errors.Is(r.PushErr, context.DeadlineExceeded) || sent || time.Since(begin) > 5*time.Second {
		t.Errorf("push %v, sent %v, took %v", r.PushErr, sent, time.Since(begin))
	}
	// Past the push deadline already: no push call at all.
	called := false
	p.Push = func(context.Context) error { called = true; return nil }
	if r := Run(context.Background(), time.Now().Add(-PushUntil-time.Second), p); called || r.PushErr == nil {
		t.Errorf("push after its deadline: %v %v", called, r.PushErr)
	}
}

// Issue #75: temp files a killed run left are gone after the next run;
// other files, a temp-like directory and symlinks are left alone.
func TestRemoveTemp(t *testing.T) {
	in, dir := newIntake(t)
	if _, err := OpenStore(dir, anna); err != nil {
		t.Fatal(err)
	}
	keep := []string{"seen.json", "incoming/x.json", ".seen.json.tmp-", ".seen.json.tmp-12a", "seen.json.tmp-1"}
	gone := []string{".seen.json.tmp-123", "incoming/.ab.json.tmp-9", "tenants/" + anna + "/requests/." + uuid + ".json.tmp-77"}
	for _, f := range append(keep, gone...) {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(dir, ".d.tmp-5"), 0o700)
	outside := filepath.Join(t.TempDir(), ".o.tmp-1")
	os.WriteFile(outside, []byte("x"), 0o600)
	os.Symlink(outside, filepath.Join(dir, ".l.tmp-2"))
	r := Run(context.Background(), time.Now(), Phases{Intake: in, Source: &fakeAPI{}, Order: func() []string { return nil },
		Push: func(context.Context) error { return nil }, Send: func(context.Context) error { return nil }})
	if r.TempRemoved != len(gone) || r.TempErr != nil {
		t.Errorf("removed %d (%v), want %d", r.TempRemoved, r.TempErr, len(gone))
	}
	for _, f := range gone {
		if _, err := os.Stat(filepath.Join(dir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still there", f)
		}
	}
	for _, f := range append(keep, ".d.tmp-5", ".l.tmp-2") {
		if _, err := os.Lstat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s removed", f)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("symlink target removed")
	}
}

func TestRunOrder(t *testing.T) {
	in, _ := newIntake(t)
	api := &fakeAPI{entries: [][]byte{entry(t, anna, "G")}, pullErr: 1}
	var seq []string
	p := Phases{
		Intake: in, Source: api,
		Order: func() []string { return []string{"bob-a1b2c3", anna} },
		Turn: func(_ context.Context, tenant string, es []Pending) error {
			seq = append(seq, "turn:"+tenant)
			if tenant == "bob-a1b2c3" {
				panic("broken data")
			}
			if len(es) != 1 {
				t.Errorf("anna's turn got %d entries", len(es))
			}
			return nil
		},
		Push: func(context.Context) error { seq = append(seq, "push"); return nil },
		Send: func(context.Context) error { seq = append(seq, "send"); return nil },
	}
	r := Run(context.Background(), time.Now(), p)
	if got := strings.Join(seq, ","); got != "turn:bob-a1b2c3,turn:"+anna+",push,send" {
		t.Errorf("order: %s", got)
	}
	if r.Pull.Added != 1 || r.PullErr != nil || r.TurnErrs != 1 || r.Turns != 2 {
		t.Errorf("report: %+v (a failed pull is tried once more; a panic ends that turn only)", r)
	}
	// A failed push: no mail goes out.
	seq = nil
	p.Push = func(context.Context) error { seq = append(seq, "push"); return errors.New("api down") }
	if r := Run(context.Background(), time.Now(), p); r.SendErr == nil || strings.Contains(strings.Join(seq, ","), "send") {
		t.Errorf("send ran after a failed push: %v %v", seq, r.SendErr)
	}
	// Past the turn budget: no turn starts, push and send still run.
	seq = nil
	p.Push = func(context.Context) error { seq = append(seq, "push"); return nil }
	Run(context.Background(), time.Now().Add(-TurnsUntil-time.Second), p)
	if got := strings.Join(seq, ","); got != "push,send" {
		t.Errorf("past the turn budget: %s", got)
	}
	// Past the push deadline: neither push nor mail starts.
	seq = nil
	Run(context.Background(), time.Now().Add(-PushUntil-time.Second), p)
	if got := strings.Join(seq, ","); got != "" {
		t.Errorf("past the push deadline: %s", got)
	}
}

// RequestDirs lists only real directories with a requests directory whose
// name is a tenant name.
func TestRequestDirs(t *testing.T) {
	dir := t.TempDir()
	if ns, err := RequestDirs(dir); err != nil || ns != nil {
		t.Fatalf("no tenants dir: %v %v", ns, err)
	}
	ts := filepath.Join(dir, "tenants")
	for _, d := range []string{"bob-123456/requests", "no-requests", "Bad_Name/requests", "file-only"} {
		if err := os.MkdirAll(filepath.Join(ts, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ts, "file-only", "requests"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ts, "bob-123456"), filepath.Join(ts, "link-123456")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ts, "inner-link"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ts, "bob-123456", "requests"), filepath.Join(ts, "inner-link", "requests")); err != nil {
		t.Fatal(err)
	}
	ns, err := RequestDirs(dir)
	if err != nil || strings.Join(ns, ",") != "bob-123456" {
		t.Errorf("got %v %v", ns, err)
	}
}
