// SPDX-License-Identifier: AGPL-3.0-or-later

// Package provision is the work of anarchy-provision, the root helper
// (design 3.17): the tenant commands that write root-owned files. It is
// the only writer of the tenant list and the tenant files; core reads them
// and cannot write them (its sandbox mounts /etc/anarchy read-only), and
// of Radicale's users file: only the lines of the tenant it was called
// for, and of its probe user.
package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// Env is where and how the helper works.
type Env struct {
	Etc  string    // /etc/anarchy
	Gid  int       // group of the files core reads (anarchy-core)
	Rand io.Reader // crypto/rand.Reader
	Out  io.Writer // the command's output (it holds the tenant's password once)
	Log  io.Writer // alerts and warnings
	// LockWait is how long a command waits for another one to finish.
	LockWait time.Duration

	hook func(step string) error // tests: stop after a step of add
}

// baseRe is the part of a name the operator gives: lower-case letters and
// digits in groups joined by single hyphens, at most 23 characters, so
// base-xxxxxx fits the 30 of a tenant name.
var baseRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const (
	baseMax   = 30 - 7
	randChars = "abcdefghijklmnopqrstuvwxyz0123456789"
	randLen   = 6
	// nameTries bounds the draws of a new name: a draw is refused only when
	// the name is taken, which is rare (36^6 names per base).
	nameTries = 10
)

func (e *Env) list() string    { return filepath.Join(e.Etc, "tenants.list") }
func (e *Env) tenants() string { return filepath.Join(e.Etc, "tenants") }
func (e *Env) file(n string) string {
	return filepath.Join(e.tenants(), n+".toml")
}

// lock takes the helper's lock, one command at a time; a second one
// waits for it (up to LockWait).
func (e *Env) lock() (func(), error) {
	deadline := time.Now().Add(e.LockWait)
	for {
		unlock, err := core.Lock(filepath.Join(e.Etc, "provision.lock"))
		if !errors.Is(err, core.ErrLocked) {
			return unlock, err
		}
		if time.Now().After(deadline) {
			return nil, errors.New("another tenant command is still running")
		}
		time.Sleep(lockRetry)
	}
}

const lockRetry = 200 * time.Millisecond

// load reads the main config and the tenant list.
func (e *Env) load() (*config.Main, *config.TenantList, error) {
	m, err := config.LoadMain(filepath.Join(e.Etc, "anarchy.toml"))
	if err != nil {
		return nil, nil, err
	}
	l, err := config.LoadTenantList(e.list())
	if err != nil {
		return nil, nil, err
	}
	return m, l, nil
}

// randName draws base-xxxxxx with 6 characters of a-z0-9, without bias.
func (e *Env) randName(base string) (string, error) {
	out := []byte(base + "-")
	var b [1]byte
	for len(out) < len(base)+1+randLen {
		if _, err := io.ReadFull(e.Rand, b[:]); err != nil {
			return "", fmt.Errorf("random: %w", err)
		}
		if b[0] < 252 { // 252 = 7 * 36: the rest would favour some characters
			out = append(out, randChars[b[0]%36])
		}
	}
	return string(out), nil
}

// emptyTenant is the default config of a new tenant: nothing set, so its
// page stays off until tenant set gives the required fields, and it
// offers no slots until the weekly hours are set (design 3.6).
func emptyTenant(name string) []byte {
	return []byte("# Settings of tenant " + name + " (see tenant.example.toml).\n" +
		"# Change them with: anarchyctl tenant set " + name + " < file\n")
}

// Add is `tenant add <base> [--existing-user <user> [--calendar <path>]]`
// (design 3.16, 3.17): it draws the tenant's name, refuses names and users
// that are taken, writes the list entry (adding), the default config, then
// the status active.
func (e *Env) Add(base, user, calendar string) error {
	if len(base) > baseMax || !baseRe.MatchString(base) {
		return fmt.Errorf("name %+q: want 1 to %d of a-z 0-9 in groups joined by single hyphens", base, baseMax)
	}
	managed := user == ""
	if managed && calendar != "" {
		return errors.New("--calendar needs --existing-user: a new account uses <name>/calendar")
	}
	if user == ProbeUser {
		return errors.New("--existing-user: the probe user is never a tenant")
	}
	if !managed && !config.ValidRadicaleUser(user) {
		return fmt.Errorf("--existing-user %+q: want 3 to 64 of a-z 0-9 _ -, not starting with svc_", user)
	}
	if !managed && calendar == "" {
		calendar = user + "/calendar"
	}
	if !managed {
		if err := config.CheckBusyCollection(user, calendar); err != nil {
			return fmt.Errorf("--calendar: %w", err)
		}
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	m, l, err := e.load()
	if err != nil {
		return err
	}
	// Counted as core counts: one more must keep core's run under its cap
	// and every working page inside the quarter rule (design 3.18).
	count, err := e.tenantCount(m, l)
	if err != nil {
		return err
	}
	if count >= syncapi.MaxTenants {
		return fmt.Errorf("%d tenants and tenant files, at most %d", count, syncapi.MaxTenants)
	}
	if err := e.quarterHolds(m, l, count+1); err != nil {
		return err
	}
	users, err := loadUsers(m.Radicale.UsersFile)
	if err != nil {
		return err
	}
	owners := map[string]string{} // Radicale user → tenant
	for _, t := range l.Tenants {
		owners[t.RadicaleUser] = t.Name
	}
	keep := "" // svc_<user> of the existing user being added
	if !managed {
		keep = user
	}
	if err := ghostSvc(users, l, keep); err != nil {
		return err
	}
	if !managed {
		if users[user] != user { // exactly: without lc_username Bob is not bob
			return fmt.Errorf("--existing-user %s: not in Radicale's users file", user)
		}
		if t := owners[user]; t != "" {
			return fmt.Errorf("--existing-user %s: already the Radicale user of tenant %s", user, t)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), RunLimit)
	defer cancel()
	if err := e.liveProbe(ctx, m, l, keep); err != nil {
		return err
	}
	if users, err = loadUsers(m.Radicale.UsersFile); err != nil { // the probe may have added its user
		return err
	}
	name, err := e.newName(base, l, users)
	if err != nil {
		return err
	}
	if managed {
		user, calendar = name, name+"/calendar"
	}
	l.Tenants = append(l.Tenants, config.ListEntry{Name: name, Status: config.StatusAdding, RadicaleUser: user, AccountManaged: managed, BusyCollection: calendar})
	if err := e.writeList(l); err != nil {
		return err
	}
	if err := e.step("list"); err != nil {
		return err
	}
	return e.complete(ctx, m, l, name)
}

// ghostSvc refuses a svc_ login that is no tenant's service user: rule 1
// of the rights file gives svc_<x> read access to x/calendar (design 3.17).
// svc_<keep> is allowed: the existing user being added gets it as its
// service user (a page made by hand before the tenant list has one).
func ghostSvc(users map[string]string, l *config.TenantList, keep string) error {
	owners := map[string]bool{}
	for _, t := range l.Tenants {
		owners[t.RadicaleUser] = true
	}
	for u := range users { // lower case: a login in any case counts
		if x, ok := strings.CutPrefix(u, "svc_"); ok && !owners[x] && (keep == "" || x != keep) {
			return fmt.Errorf("users file: login %+q starts with svc_ but is not the service user of a tenant in the tenant list; remove it first", u)
		}
	}
	return nil
}

// newName draws a name that no tenant, deleted tenant, tenant file or
// Radicale user (also as svc_<name>) has.
func (e *Env) newName(base string, l *config.TenantList, users map[string]string) (string, error) {
	deleted := map[string]bool{}
	for _, n := range l.Deleted {
		deleted[n] = true
	}
	for range nameTries {
		n, err := e.randName(base)
		if err != nil {
			return "", err
		}
		_, isUser := users[n]
		_, isSvc := users["svc_"+n]
		if !config.ValidTenantName(n) || l.Entry(n) != nil || deleted[n] || isUser || isSvc {
			continue
		}
		switch _, err := os.Lstat(e.file(n)); {
		case errors.Is(err, os.ErrNotExist):
			return n, nil
		case err != nil:
			return "", err
		}
	}
	return "", fmt.Errorf("no free name for %s in %d tries", base, nameTries)
}

func (e *Env) writeList(l *config.TenantList) error {
	b, err := l.Marshal()
	if err != nil {
		return err
	}
	if err := core.WriteAtomic(e.Etc, "tenants.list", b, 0o640, e.Gid); err != nil {
		return fmt.Errorf("tenant list: %w", err)
	}
	return nil
}

func (e *Env) printAdded(t config.ListEntry, pass string) {
	w := e.Out
	fmt.Fprintf(w, "anarchy-provision: tenant %s added; its page is off until its settings are set\n", t.Name)
	if t.AccountManaged {
		fmt.Fprintf(w, "  Radicale user: %s, password (shown only now; hand it to the tenant): %s\n", t.RadicaleUser, pass)
	} else {
		fmt.Fprintf(w, "  Radicale user: %s (existing, its password unchanged); service user svc_%s made\n", t.RadicaleUser, t.RadicaleUser)
	}
	fmt.Fprintf(w, "  busy calendar: %s\n", t.BusyCollection)
	fmt.Fprintf(w, "  settings: anarchyctl tenant set %s < file (see examples/tenant.example.toml)\n", t.Name)
}

// printRules prints the two rights rules a busy calendar other than
// <user>/calendar needs (design 3.17): before the first login, which
// fails without them.
func (e *Env) printRules(t config.ListEntry) {
	if t.BusyCollection == t.RadicaleUser+"/calendar" {
		return
	}
	// Rule 1 of the rights file covers only <user>/calendar. User and
	// collection are of a-z A-Z 0-9 . _ -: only the dot is special in a
	// pattern, and neither has braces.
	u, c := regexp.QuoteMeta(t.RadicaleUser), regexp.QuoteMeta(t.BusyCollection)
	fmt.Fprintf(e.Out, "anarchy-provision: tenant %s: its busy calendar needs these two rules in Radicale's rights file, before rule 1, then one restart of Radicale:\n\n"+
		"[svc-calendar-%[2]s]\nuser: svc_%[3]s\ncollection: %[4]s\npermissions: r\n\n"+
		"[svc-no-calendar-%[2]s]\nuser: svc_%[3]s\ncollection: %[3]s/calendar\npermissions:\n\n", t.Name, t.RadicaleUser, u, c)
}

// tenantCount is the number of tenants for the quarter rule, counted as
// core counts them: every tenant of the list and every other tenant file.
func (e *Env) tenantCount(m *config.Main, l *config.TenantList) (int, error) {
	set, err := config.LoadTenants(e.tenants(), l, m)
	if err != nil {
		return 0, err
	}
	return len(l.Tenants) + len(set.Unlisted) + len(set.BadNames), nil
}

// quarterHolds refuses when a page whose settings load now would not load
// at n tenants (the quarter rule of the mail budgets applies from 4 on).
func (e *Env) quarterHolds(m *config.Main, l *config.TenantList, n int) error {
	var off []string
	for _, t := range l.Tenants {
		if t.Status != config.StatusActive {
			continue
		}
		if _, err := config.LoadTenantFile(e.file(t.Name), m, n-1); err != nil {
			continue // off already
		}
		if _, err := config.LoadTenantFile(e.file(t.Name), m, n); err != nil {
			off = append(off, t.Name)
		}
	}
	if len(off) > 0 {
		return fmt.Errorf("with one more tenant these pages would go off (quarter rule of mails_day / confirm_mails_day): %s; lower their values first", strings.Join(off, ", "))
	}
	return nil
}

// activeEntry returns the entry of tenant name if it is active.
func activeEntry(l *config.TenantList, name string) (*config.ListEntry, error) {
	if !config.ValidTenantName(name) {
		return nil, fmt.Errorf("%+q: not a tenant name", name)
	}
	t := l.Entry(name)
	switch {
	case t == nil:
		return nil, fmt.Errorf("tenant %s: not in the tenant list", name)
	case t.Status != config.StatusActive:
		return nil, fmt.Errorf("tenant %s: status %s, not active", name, t.Status)
	}
	return t, nil
}

// Set is `tenant set <name>`, the settings on in (design 3.6, 3.20): the
// whole new tenant file, checked as core loads it; on any error nothing is
// written. Only printable text: UTF-8 without control characters but tab
// and newline, since the file is kept as given.
func (e *Env) Set(name string, in io.Reader) error {
	if !config.ValidTenantName(name) {
		return fmt.Errorf("%+q: not a tenant name", name)
	}
	b, err := io.ReadAll(io.LimitReader(in, maxSettings+1))
	if err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	if len(b) > maxSettings {
		return fmt.Errorf("settings: larger than %d bytes", maxSettings)
	}
	if !utf8.Valid(b) {
		return errors.New("settings: not valid UTF-8")
	}
	for i, r := range string(b) {
		if r < 0x20 && r != '\t' && r != '\n' || r == 0x7f || r >= 0x80 && r < 0xa0 {
			return fmt.Errorf("settings: control character at byte %d", i)
		}
	}
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	m, l, err := e.load()
	if err != nil {
		return err
	}
	if _, err := activeEntry(l, name); err != nil {
		return err
	}
	n, err := e.tenantCount(m, l)
	if err != nil {
		return err
	}
	s, err := config.CheckTenantFile(b, m, n)
	if err != nil {
		return fmt.Errorf("settings refused, nothing written: %w", err)
	}
	if err := core.WriteAtomic(e.tenants(), name+".toml", b, 0o640, e.Gid); err != nil {
		return fmt.Errorf("tenant %s: %w", name, err)
	}
	fmt.Fprintf(e.Out, "anarchy-provision: tenant %s: settings written; core's next run uses them\n", name)
	if noHours(s.Windows) {
		fmt.Fprintf(e.Out, "  no weekly hours set: the page offers no slots\n")
	}
	return nil
}

// maxSettings is the size cap of a tenant file (config's cap of every
// config file).
const maxSettings = 64 << 10

func noHours(w config.Windows) bool {
	return len(w.Mon)+len(w.Tue)+len(w.Wed)+len(w.Thu)+len(w.Fri)+len(w.Sat)+len(w.Sun) == 0
}

// Show is `tenant show <name>`: the list entry and whether the settings
// load. Read only; no lock (both files are replaced by rename).
func (e *Env) Show(name string) error {
	if !config.ValidTenantName(name) {
		return fmt.Errorf("%+q: not a tenant name", name)
	}
	m, l, err := e.load()
	if err != nil {
		return err
	}
	t := l.Entry(name)
	if t == nil {
		for _, d := range l.Deleted {
			if d == name {
				return fmt.Errorf("tenant %s: deleted", name)
			}
		}
		return fmt.Errorf("tenant %s: not in the tenant list", name)
	}
	acc := "existing (account_managed: no)"
	if t.AccountManaged {
		acc = "made by anarchy (account_managed: yes)"
	}
	w := e.Out
	fmt.Fprintf(w, "tenant %s\n  status: %s\n  Radicale user: %s, %s\n  busy calendar: %s\n  settings file: %s\n",
		t.Name, t.Status, t.RadicaleUser, acc, t.BusyCollection, e.file(name))
	if t.Status == config.StatusAdding {
		return nil
	}
	n, err := e.tenantCount(m, l)
	if err != nil {
		return err
	}
	switch s, err := config.LoadTenantFile(e.file(name), m, n); {
	case err != nil:
		// The file may not be one set wrote: its text quoted, in ASCII.
		fmt.Fprintf(w, "  settings: do not load, page off: %+q\n", err)
	case noHours(s.Windows):
		fmt.Fprintf(w, "  settings: ok; no weekly hours set, the page offers no slots\n")
	default:
		fmt.Fprintf(w, "  settings: ok\n")
	}
	return nil
}
