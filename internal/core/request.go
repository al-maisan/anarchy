// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/al-maisan/anarchy/internal/keys"
)

// StateVersion is the version of the request state format. Core refuses a
// newer one; `anarchy migrate` upgrades an older one (design 3.5).
// Version 2 adds the rescheduling state and its fields (design 3.19).
const StateVersion = 2

// maxRequestFile caps one request state file.
const maxRequestFile = 64 << 10

// Request is the durable state of one request. Fields beyond these belong
// to the state machine (design 3.5, 3.19) and are kept in Data, untouched
// by the engine.
type Request struct {
	StateVersion int             `json:"state_version"`
	ID           string          `json:"id"`
	Epoch        int             `json:"epoch"` // master key epoch its links and marks use (design 3.3)
	State        string          `json:"state"`
	IntakeMS     int64           `json:"intake_ms"` // core's clock when the request was taken in
	Data         json.RawMessage `json:"data,omitempty"`
}

// Store keeps the request state of one tenant in
// <state>/tenants/<name>/requests/<id>.json.
type Store struct {
	dir    string
	writes int // durable changes made through this Store (design 3.16: progress)
}

var tenantRe = regexp.MustCompile(`^[a-z0-9-]{3,30}$`)

// OpenStore opens (and creates) a tenant's request directory.
func OpenStore(stateDir, tenant string) (*Store, error) {
	if !tenantRe.MatchString(tenant) {
		return nil, errors.New("not a tenant name")
	}
	dir := filepath.Join(stateDir, "tenants", tenant, "requests")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// Save writes a request durably.
func (s *Store) Save(r *Request) error {
	if !keys.ValidRequestID(r.ID) {
		return errors.New("save: not a request ID")
	}
	if r.StateVersion == 0 {
		r.StateVersion = StateVersion
	}
	if r.StateVersion != StateVersion {
		return fmt.Errorf("save: state version %d, this build writes %d", r.StateVersion, StateVersion)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(b) > maxRequestFile {
		return errors.New("save: request state too large")
	}
	if err := writeAtomic(s.dir, r.ID+".json", b); err != nil {
		return err
	}
	s.writes++
	return nil
}

// Writes counts the request files this Store wrote or deleted.
func (s *Store) Writes() int { return s.writes }

// ErrNewerState: the file was written by a newer build. ErrOlderState: by
// an older one, and not migrated yet.
var (
	ErrNewerState = errors.New("request state from a newer version")
	ErrOlderState = errors.New("request state from an older version, run `anarchy migrate`")
)

// Load reads one request. A newer state version is refused, an older one
// too (it must be migrated first).
func (s *Store) Load(id string) (*Request, error) {
	if !keys.ValidRequestID(id) {
		return nil, errors.New("load: not a request ID")
	}
	b, err := readCapped(filepath.Join(s.dir, id+".json"), maxRequestFile)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var r Request
	if err := d.Decode(&r); err != nil {
		return nil, fmt.Errorf("load %s: malformed state", id)
	}
	switch {
	case r.StateVersion > StateVersion:
		return nil, ErrNewerState
	case r.StateVersion < StateVersion:
		return nil, fmt.Errorf("load %s: %w", id, ErrOlderState)
	case r.ID != id:
		return nil, fmt.Errorf("load %s: file holds another ID", id)
	}
	return &r, nil
}

// IDs lists the request IDs of the tenant, sorted. Other files are ignored.
func (s *Store) IDs() ([]string, error) {
	es, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range es {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && keys.ValidRequestID(id) && e.Type().IsRegular() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// Delete removes one request's state file (retention, design 3.5 step 7).
// Only a regular file with a request ID name is removed; a symlink or
// anything else is refused, never followed.
func (s *Store) Delete(id string) error {
	if !keys.ValidRequestID(id) {
		return errors.New("delete: not a request ID")
	}
	p := filepath.Join(s.dir, id+".json")
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("delete %s: not a regular file", id)
	}
	if err := os.Remove(p); err != nil {
		return err
	}
	s.writes++
	return syncDir(s.dir)
}
