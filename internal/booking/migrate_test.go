// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/core"
)

// Request files as the v0.1.0 and v0.2.0 builds wrote them (state version
// 1, made by those builds' own code; testdata/state-v1): refused before
// migrate, upgraded by core.Steps, then loaded by the engine with their
// state and data unchanged; the copies hold the old bytes.
func TestMigrateReleaseFiles(t *testing.T) {
	fs, _ := filepath.Glob("testdata/state-v1/*.json")
	if len(fs) != 5 {
		t.Fatalf("fixtures: %v", fs)
	}
	dir := t.TempDir()
	store, err := core.OpenStore(dir, "anna-k7q2x9")
	if err != nil {
		t.Fatal(err)
	}
	old := map[string][]byte{}
	for _, f := range fs {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var r core.Request
		if err := json.Unmarshal(b, &r); err != nil || r.StateVersion != 1 {
			t.Fatalf("%s: %v version %d", f, err, r.StateVersion)
		}
		old[r.ID] = b
		if err := os.WriteFile(filepath.Join(dir, "tenants", "anna-k7q2x9", "requests", r.ID+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := loadAll(store); err == nil || !strings.Contains(err.Error(), "run `anarchy migrate`") {
		t.Fatalf("before migrate: %v", err)
	}
	copyTo := filepath.Join(t.TempDir(), "copy")
	if rep, err := core.Migrate(dir, copyTo, core.Steps); err != nil || rep.Checked != 5 || rep.Migrated != 5 {
		t.Fatalf("migrate: %+v %v", rep, err)
	}
	rs, err := loadAll(store)
	if err != nil || len(rs) != 5 {
		t.Fatalf("after migrate: %d %v", len(rs), err)
	}
	for _, r := range rs {
		var was core.Request
		json.Unmarshal(old[r.ID], &was)
		if r.StateVersion != core.StateVersion || r.State != was.State || r.Epoch != was.Epoch || r.IntakeMS != was.IntakeMS || !bytes.Equal(r.Request.Data, was.Data) {
			t.Errorf("%s: %+v, was %+v", r.ID, r.Request, was)
		}
		if b, err := os.ReadFile(filepath.Join(copyTo, "anna-k7q2x9", r.ID+".json")); err != nil || !bytes.Equal(b, old[r.ID]) {
			t.Errorf("%s: copy %v", r.ID, err)
		}
		if r.State == Rescheduling && (r.d.Move == nil || !r.d.CancelPending || r.d.Move.Actor != ActorHost) {
			t.Errorf("%s: the move is lost: %+v", r.ID, r.d)
		}
	}
}
