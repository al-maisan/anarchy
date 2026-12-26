// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
)

// putRequest stores a request of tenant in state, its slot at start.
func putRequest(t *testing.T, state, tenant, st string, start time.Time) string {
	t.Helper()
	id, err := keys.NewRequestID()
	if err != nil {
		t.Fatal(err)
	}
	d, _ := json.Marshal(booking.Data{Slot: slotenc.ID(start.UTC().Truncate(time.Minute), 30*time.Minute),
		Name: "Guest", Email: "guest@example.net"})
	s, err := core.OpenStore(state, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(&core.Request{ID: id, Epoch: 1, State: st, IntakeMS: 1, Data: d}); err != nil {
		t.Fatal(err)
	}
	return id
}

func readRequest(t *testing.T, state, tenant, id string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "tenants", tenant, "requests", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// cancel --request moves a booked request to cancelling as a host cancel,
// under the lock, and touches no other request.
func TestCancelCommand(t *testing.T) {
	_, _, state := coreEnv(t)
	core.CheckClock(state, time.Now())
	id := putRequest(t, state, "anna-k7q2x9", booking.Booked, time.Now().Add(48*time.Hour))
	other := putRequest(t, state, "anna-k7q2x9", booking.Booked, time.Now().Add(48*time.Hour))
	before := readRequest(t, state, "anna-k7q2x9", other)
	var out, errb bytes.Buffer
	if code := runCancel([]string{"--request", id}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "tenant anna-k7q2x9: cancelling") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
	}
	var r core.Request
	var d booking.Data
	if json.Unmarshal(readRequest(t, state, "anna-k7q2x9", id), &r) != nil || json.Unmarshal(r.Data, &d) != nil ||
		r.State != booking.Cancelling || !d.CancelHost || d.CancelMS == 0 {
		t.Errorf("state %s, host %v, cancel_ms %d", r.State, d.CancelHost, d.CancelMS)
	}
	if !bytes.Equal(before, readRequest(t, state, "anna-k7q2x9", other)) {
		t.Error("another request changed")
	}
}

// What cancel --request refuses, each by its rule, with the request left
// as it was.
func TestCancelCommandRefused(t *testing.T) {
	var out, errb bytes.Buffer
	id0, _ := keys.NewRequestID()
	for _, args := range [][]string{nil, {"--request"}, {"--request", "x"}, {"--request", strings.ToUpper(id0)},
		{"--request", "../" + id0}, {"--request", id0, "x"}, {"--tenant", id0}, {"--address", id0}} {
		if code := runCancel(args, &out, &errb); code != exitUsage || !strings.Contains(errb.String(), "usage: anarchy cancel --request") {
			t.Errorf("%q: code %d", args, code)
		}
	}

	etc, creds, state := coreEnv(t)
	future, past := time.Now().Add(48*time.Hour), time.Now().Add(-time.Hour)
	booked := putRequest(t, state, "anna-k7q2x9", booking.Booked, future)
	refused := func(name, id, part string) {
		t.Helper()
		var before []byte
		if id != "" {
			before = readRequest(t, state, "anna-k7q2x9", id)
		} else {
			id = id0
		}
		var out, errb bytes.Buffer
		if code := runCancel([]string{"--request", id}, &out, &errb); code != 1 || !strings.Contains(errb.String(), part) {
			t.Errorf("%s: code %d, err %q, want %q", name, code, errb.String(), part)
		}
		if before != nil && !bytes.Equal(before, readRequest(t, state, "anna-k7q2x9", id)) {
			t.Errorf("%s: the request changed", name)
		}
	}

	refused("no clock record", booked, "clock record")
	core.CheckClock(state, time.Now().Add(-4*24*time.Hour))
	core.CheckClock(state, time.Now())
	refused("clock pause", booked, "paused for a clock step")
	core.AcceptClock(state, time.Now().Add(time.Hour))
	refused("clock before the last run", booked, "paused for a clock step")
	core.AcceptClock(state, time.Now())

	unlock, err := core.Lock(filepath.Join(state, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	refused("lock held", booked, "lock held")
	unlock()

	t.Setenv("CREDENTIALS_DIRECTORY", "rel")
	refused("relative credentials", booked, "CREDENTIALS_DIRECTORY must be an absolute path")
	t.Setenv("CREDENTIALS_DIRECTORY", creds)

	refused("unknown", "", "no tenant has this request")
	stray := putRequest(t, state, "zora-x1y2z3", booking.Booked, future)
	var out2, errb2 bytes.Buffer
	if code := runCancel([]string{"--request", stray}, &out2, &errb2); code != 1 || !strings.Contains(errb2.String(), "no tenant has this request") {
		t.Errorf("tenant without a file: code %d, err %q", code, errb2.String())
	}
	refused("open", putRequest(t, state, "anna-k7q2x9", booking.ConfirmSent, future), "only a booked request can be cancelled")
	refused("cancelling", putRequest(t, state, "anna-k7q2x9", booking.Cancelling, future), "only a booked request can be cancelled")
	refused("cancelled", putRequest(t, state, "anna-k7q2x9", booking.Cancelled, future), "only a booked request can be cancelled")
	refused("started", putRequest(t, state, "anna-k7q2x9", booking.Booked, past), "the booking has started")

	link := filepath.Join(state, "tenants", "anna-k7q2x9", "requests", id0+".json")
	if err := os.Symlink(filepath.Join(state, "tenants", "anna-k7q2x9", "requests", booked+".json"), link); err != nil {
		t.Fatal(err)
	}
	refused("symlinked state file", "", "too many levels of symbolic links")
	os.Remove(link)

	// The same ID in two tenants' state: refused, neither changes.
	tf, _ := os.ReadFile(filepath.Join(etc, "tenants", "anna-k7q2x9.toml"))
	os.WriteFile(filepath.Join(etc, "tenants", "ben-p3m8w2.toml"), tf, 0o600)
	const ben = "ben-p3m8w2"
	listTenants(t, etc, "anna-k7q2x9", ben)
	os.WriteFile(filepath.Join(creds, "radicale_svc_"+ben), []byte("s\n"), 0o600)
	if _, err := core.OpenStore(state, "ben-p3m8w2"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(state, "tenants", "ben-p3m8w2", "requests", booked+".json"), readRequest(t, state, "anna-k7q2x9", booked), 0o600)
	refused("in two tenants", booked, "in more than one tenant")
	os.Remove(filepath.Join(state, "tenants", "ben-p3m8w2", "requests", booked+".json"))

	// A tenant whose settings do not load: core would not act on it.
	edit(t, filepath.Join(etc, "tenants", "anna-k7q2x9.toml"), `time_zone = "Europe/Berlin"`, `time_zone = "Nowhere/City"`)
	refused("tenant off", booked, "tenant anna-k7q2x9: its settings do not load")
}
