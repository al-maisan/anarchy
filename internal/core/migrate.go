// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/al-maisan/anarchy/internal/keys"
)

// Step upgrades one request state file from version n to n+1 (the whole
// file in, the whole file out).
type Step func(old []byte) ([]byte, error)

// Steps are the upgrades this build knows, by the version they start
// from; a build that raises StateVersion adds its step here.
var Steps = map[int]Step{1: step1}

// step1: version 2 adds the rescheduling state and its fields (design
// 3.19) to the request data. Every version-1 file is valid version-2 data
// (the v0.2.0 build already wrote those fields under version 1), so the
// step only raises the version: an older build then refuses the file as
// newer instead of as malformed.
var errNotV1 = errors.New("not a version-1 request state")

func step1(old []byte) ([]byte, error) {
	d := json.NewDecoder(bytes.NewReader(old))
	d.DisallowUnknownFields()
	var r Request
	if d.Decode(&r) != nil || r.StateVersion != 1 {
		return nil, errNotV1
	}
	if _, err := d.Token(); err != io.EOF { // nothing after the object
		return nil, errNotV1
	}
	r.StateVersion = 2
	return json.Marshal(&r)
}

// MigrateReport counts what Migrate did.
type MigrateReport struct {
	Checked, Migrated int
}

type migration struct {
	dir, name string // the request directory and file name
	old, new  []byte
	tenant    string
}

// Migrate upgrades every older request state file to StateVersion
// (`anarchy migrate`, design 3.5), the caller holding core's lock. First
// every file is read and upgraded in memory; a newer version, a missing
// step or a result that does not load stops it before anything is
// written. Then a copy of every file it will change goes to copyTo (a new
// directory, outside the small state filesystem), and only then the files
// are replaced. Symlinks and other odd entries are refused, never
// followed.
func Migrate(stateDir, copyTo string, steps map[int]Step) (MigrateReport, error) {
	var rep MigrateReport
	var todo []migration
	root := filepath.Join(stateDir, "tenants")
	if fi, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return rep, nil
	} else if err != nil {
		return rep, err
	} else if !fi.IsDir() {
		return rep, errors.New("tenants: not a directory")
	}
	tenants, err := os.ReadDir(root)
	if err != nil {
		return rep, err
	}
	for _, t := range tenants {
		if !t.IsDir() || !tenantRe.MatchString(t.Name()) {
			if t.Type()&os.ModeSymlink != 0 {
				return rep, fmt.Errorf("tenants/%s: a symlink", t.Name())
			}
			continue
		}
		dir := filepath.Join(root, t.Name(), "requests")
		fi, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return rep, err
		}
		if !fi.IsDir() {
			return rep, fmt.Errorf("%s/requests: not a directory", t.Name())
		}
		es, err := os.ReadDir(dir)
		if err != nil {
			return rep, err
		}
		for _, e := range es {
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || !keys.ValidRequestID(id) {
				continue // temp files and strangers are not request state
			}
			if !e.Type().IsRegular() {
				return rep, fmt.Errorf("%s/%s: not a regular file", t.Name(), e.Name())
			}
			b, err := readCapped(filepath.Join(dir, e.Name()), maxRequestFile)
			if err != nil {
				return rep, err
			}
			rep.Checked++
			out, changed, err := upgrade(b, id, steps)
			if err != nil {
				return rep, fmt.Errorf("%s/%s: %w", t.Name(), e.Name(), err)
			}
			if changed {
				todo = append(todo, migration{dir: dir, name: e.Name(), old: b, new: out, tenant: t.Name()})
			}
		}
	}
	if len(todo) == 0 {
		return rep, nil
	}
	if !filepath.IsAbs(copyTo) {
		return rep, errors.New("the copy directory must be an absolute path")
	}
	if err := os.Mkdir(copyTo, 0o700); err != nil {
		return rep, fmt.Errorf("copy directory: %w (it must not exist yet)", err)
	}
	for _, m := range todo {
		d := filepath.Join(copyTo, m.tenant)
		if err := os.MkdirAll(d, 0o700); err != nil {
			return rep, err
		}
		if err := writeAtomic(d, m.name, m.old); err != nil {
			return rep, err
		}
	}
	if err := syncDir(copyTo); err != nil {
		return rep, err
	}
	for _, m := range todo {
		if err := writeAtomic(m.dir, m.name, m.new); err != nil {
			return rep, err
		}
		rep.Migrated++
	}
	return rep, nil
}

// upgrade runs the steps from the file's version up to StateVersion and
// checks that the result loads like any request file.
func upgrade(b []byte, id string, steps map[int]Step) ([]byte, bool, error) {
	v, err := stateVersion(b)
	if err != nil {
		return nil, false, err
	}
	switch {
	case v > StateVersion:
		return nil, false, ErrNewerState
	case v == StateVersion:
		return b, false, nil
	}
	for ; v < StateVersion; v++ {
		step := steps[v]
		if step == nil {
			return nil, false, fmt.Errorf("no upgrade from state version %d", v)
		}
		if b, err = step(b); err != nil {
			return nil, false, fmt.Errorf("upgrade from version %d: %w", v, err)
		}
		if len(b) > maxRequestFile {
			return nil, false, errors.New("upgraded state too large")
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var r Request
	if d.Decode(&r) != nil || r.StateVersion != StateVersion || r.ID != id {
		return nil, false, errors.New("the upgraded state does not load")
	}
	return b, true, nil
}

// stateVersion reads only the version of a request file.
func stateVersion(b []byte) (int, error) {
	var v struct {
		StateVersion *int `json:"state_version"`
	}
	if json.Unmarshal(b, &v) != nil || v.StateVersion == nil || *v.StateVersion < 0 {
		return 0, errors.New("malformed state")
	}
	return *v.StateVersion, nil
}
