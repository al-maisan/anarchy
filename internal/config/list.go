// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Status values of a tenant in the tenant list (design 3.17).
const (
	StatusAdding   = "adding"   // tenant add has not finished: no page
	StatusActive   = "active"   // the page runs
	StatusDeleting = "deleting" // tenant delete has begun: page off
)

// ListEntry is one tenant in the tenant list (design 3.17).
type ListEntry struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	RadicaleUser   string `json:"radicale_user"`
	AccountManaged bool   `json:"account_managed"` // anarchy made the Radicale user (= Name)
	BusyCollection string `json:"busy_collection"` // <radicale_user>/<collection>; only it blocks slots
}

// TenantList is /etc/anarchy/tenants.list: the tenants and the deleted
// names, which are never used again (design 3.16, 3.17). Only
// anarchy-provision writes it, always in the form Marshal gives.
type TenantList struct {
	V       int         `json:"v"`
	Tenants []ListEntry `json:"tenants"`
	Deleted []string    `json:"deleted"`
}

var (
	// radicaleUserRe is the form of a Radicale user anarchy works with: the
	// form of the service password credentials (radicale_svc_<user>).
	radicaleUserRe = regexp.MustCompile(`^[a-z0-9_-]{3,64}$`)
	// collectionRe is one path segment of a collection; no leading dot.
	collectionRe = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$`)
)

// ValidRadicaleUser reports whether u can be a tenant's Radicale user: the
// form of radicaleUserRe and no svc_ prefix (rule 1 of the rights file
// would make svc_bob read bob/calendar, design 3.17).
func ValidRadicaleUser(u string) bool {
	return radicaleUserRe.MatchString(u) && !strings.HasPrefix(u, "svc_")
}

// CheckBusyCollection checks a busy calendar path of Radicale user u: one
// collection right under the home, not bookings (design 3.17).
func CheckBusyCollection(u, path string) error {
	seg, ok := strings.CutPrefix(path, u+"/")
	if !ok {
		return errors.New("busy calendar: want <radicale user>/<collection>")
	}
	if !collectionRe.MatchString(seg) {
		return errors.New("busy calendar: the collection is 1 to 64 of A-Z a-z 0-9 . _ -, not starting with a dot")
	}
	if strings.EqualFold(seg, "bookings") {
		return errors.New("busy calendar: must not be the bookings collection")
	}
	return nil
}

// check checks every rule of the list.
func (l *TenantList) check() error {
	if l.V != 1 {
		return fmt.Errorf("version %d: want 1", l.V)
	}
	names, users := map[string]bool{}, map[string]bool{}
	for _, n := range l.Deleted {
		if !ValidTenantName(n) {
			return fmt.Errorf("deleted name %+q: not a tenant name", n)
		}
		if names[n] {
			return fmt.Errorf("deleted name %s: twice", n)
		}
		names[n] = true
	}
	for _, e := range l.Tenants {
		if !ValidTenantName(e.Name) {
			return fmt.Errorf("tenant %+q: not a tenant name", e.Name)
		}
		if names[e.Name] {
			return fmt.Errorf("tenant %s: twice, or also a deleted name", e.Name)
		}
		names[e.Name] = true
		if e.Status != StatusAdding && e.Status != StatusActive && e.Status != StatusDeleting {
			return fmt.Errorf("tenant %s: unknown status %+q", e.Name, e.Status)
		}
		if !ValidRadicaleUser(e.RadicaleUser) {
			return fmt.Errorf("tenant %s: radicale_user %+q: want 3 to 64 of a-z 0-9 _ -, not starting with svc_", e.Name, e.RadicaleUser)
		}
		if e.AccountManaged && e.RadicaleUser != e.Name {
			return fmt.Errorf("tenant %s: a managed account must have the tenant's name as Radicale user", e.Name)
		}
		if users[e.RadicaleUser] {
			return fmt.Errorf("tenant %s: Radicale user %s belongs to another tenant", e.Name, e.RadicaleUser)
		}
		users[e.RadicaleUser] = true
		if err := CheckBusyCollection(e.RadicaleUser, e.BusyCollection); err != nil {
			return fmt.Errorf("tenant %s: %w", e.Name, err)
		}
	}
	return nil
}

// Marshal checks the list and gives its one written form: tenants sorted
// by name, deleted names sorted, indented, a final newline.
func (l *TenantList) Marshal() ([]byte, error) {
	c := TenantList{V: l.V, Tenants: slices.Clone(l.Tenants), Deleted: slices.Clone(l.Deleted)}
	if c.Tenants == nil {
		c.Tenants = []ListEntry{}
	}
	if c.Deleted == nil {
		c.Deleted = []string{}
	}
	slices.SortFunc(c.Tenants, func(a, b ListEntry) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(c.Deleted)
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("tenant list: %w", err)
	}
	b, err := json.MarshalIndent(&c, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("tenant list: %w", err)
	}
	return append(b, '\n'), nil
}

// ParseTenantList parses and checks a tenant list. The bytes must be
// exactly the form Marshal gives: this refuses, in one rule, unknown,
// repeated and differently cased keys (encoding/json takes the last of a
// repeated key and matches keys without case), unsorted entries and
// trailing data, so the list can only mean one thing.
func ParseTenantList(b []byte) (*TenantList, error) {
	var l TenantList
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("tenant list: %w", err)
	}
	want, err := l.Marshal()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(b, want) {
		return nil, errors.New("tenant list: not in the form anarchy-provision writes (edited by hand?)")
	}
	return &l, nil
}

// LoadTenantList reads the tenant list at path. A missing list is an empty
// one: before the first tenant add there is none.
func LoadTenantList(path string) (*TenantList, error) {
	b, err := readFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &TenantList{V: 1}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tenant list: %w", err)
	}
	return ParseTenantList(b)
}

// Entry returns the entry of tenant name, or nil.
func (l *TenantList) Entry(name string) *ListEntry {
	for i := range l.Tenants {
		if l.Tenants[i].Name == name {
			return &l.Tenants[i]
		}
	}
	return nil
}
