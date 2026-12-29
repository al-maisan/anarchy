// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/probe"
)

// RunLimit bounds one command's CalDAV work.
const RunLimit = 5 * time.Minute

// controlColl is the probe user's own throw-away collection.
const controlColl = "control"

func (e *Env) probeCred() string { return filepath.Join(e.Etc, "credentials", "probe") }

// Probe is `anarchy-provision probe`, run by `anarchyctl check` before
// `anarchy check` (design 3.17).
func (e *Env) Probe() error {
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	m, l, err := e.load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), RunLimit)
	defer cancel()
	if err := e.liveProbe(ctx, m, l, ""); err != nil {
		return err
	}
	fmt.Fprintln(e.Out, "anarchy-provision: live probe: ok")
	return nil
}

// probeUser returns a working login of the probe user, making it (users
// line and root credential) when either is missing or the login fails.
func (e *Env) probeUser(ctx context.Context, m *config.Main, users map[string]string) (*dav, error) {
	b, err := os.ReadFile(e.probeCred())
	pass := strings.TrimSuffix(string(b), "\n")
	if err == nil && users[ProbeUser] == ProbeUser && len(pass) == passLen {
		d, err := newDAV(m, ProbeUser, pass)
		if err != nil {
			return nil, err
		}
		if d.login(ctx, false, ProbeUser) == nil {
			return d, nil
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("probe credential: %w", err)
	}
	if pass, err = e.password(); err != nil {
		return nil, err
	}
	line, err := usersLine(ProbeUser, pass)
	if err != nil {
		return nil, err
	}
	ed, err := editUsers(m.Radicale.UsersFile, map[string]string{ProbeUser: line})
	if err != nil {
		return nil, err
	}
	d, err := newDAV(m, ProbeUser, pass)
	if err == nil {
		err = d.login(ctx, false, ProbeUser)
	}
	if err == nil {
		if err = core.WriteAtomic(filepath.Dir(e.probeCred()), filepath.Base(e.probeCred()), []byte(pass+"\n"), 0o600, -1); err != nil {
			err = fmt.Errorf("credential: %w", err)
		}
	}
	if err != nil {
		if rerr := ed.restore(); rerr != nil {
			fmt.Fprintf(e.Log, "anarchy-provision: alert users_file: making the probe user failed and the old users file could not be put back (%v); its copy is %s\n", rerr, ed.backup)
		}
		return nil, fmt.Errorf("probe user: %w", err)
	}
	ed.done()
	return d, nil
}

// liveProbe tests the running Radicale (design 3.17): htpasswd auth, each
// active tenant's service user reads its busy calendar, the probe user
// gets 403 on the home, busy calendar and bookings of one other tenant
// and on the home and calendar of every other Radicale user (the operator
// and anyone else), its writes there get 403, and it can write its own
// collection (the positive control). First, as `anarchy check` must (core
// cannot read the users file), no svc_ login but those of the tenants
// (and svc_<keep>, see ghostSvc).
func (e *Env) liveProbe(ctx context.Context, m *config.Main, l *config.TenantList, keep string) error {
	if _, err := radicaleURL(m); err != nil { // before the probe user is made
		return err
	}
	users, err := loadUsers(m.Radicale.UsersFile)
	if err != nil {
		return err
	}
	if err := ghostSvc(users, l, keep); err != nil {
		return err
	}
	p, err := e.probeUser(ctx, m, users)
	if err != nil {
		return fmt.Errorf("live probe: %w", err)
	}
	// htpasswd: a wrong password gets 401.
	bad, err := newDAV(m, ProbeUser, strings.Repeat("x", passLen))
	if err != nil {
		return err
	}
	switch code, err := bad.stat(ctx, ProbeUser); {
	case err != nil:
		return fmt.Errorf("live probe: %w", err)
	case code != http.StatusUnauthorized:
		return fmt.Errorf("live probe: a wrong password must get 401, got %d: is Radicale's auth htpasswd?", code)
	}
	if err := p.control(ctx); err != nil {
		return fmt.Errorf("live probe: positive control: %w", err)
	}
	if users, err = loadUsers(m.Radicale.UsersFile); err != nil { // the probe user may be new
		return err
	}
	owners := map[string]bool{ProbeUser: true}
	var other *config.ListEntry
	for i, t := range l.Tenants {
		owners[t.RadicaleUser] = true
		if t.Status != config.StatusActive {
			continue
		}
		if other == nil {
			other = &l.Tenants[i]
		}
		if err := e.svcReads(ctx, m, t); err != nil {
			return fmt.Errorf("live probe: tenant %s: %w", t.Name, err)
		}
	}
	var targets [][]string // collections that must answer 403
	var writes [][]string  // collections a write into must get 403
	if other != nil {
		u := other.RadicaleUser
		targets = append(targets, []string{u}, splitBusy(*other), []string{u, "bookings"})
		writes = append(writes, []string{u, "bookings"})
	}
	var rest []string
	for low, login := range users {
		if !owners[low] && !strings.HasPrefix(low, "svc_") {
			rest = append(rest, login)
		}
	}
	sort.Strings(rest)
	for _, u := range rest {
		targets = append(targets, []string{u}, []string{u, "calendar"})
		writes = append(writes, []string{u, "calendar"})
	}
	for _, segs := range targets {
		code, err := p.stat(ctx, segs...)
		if err != nil {
			return fmt.Errorf("live probe: %w", err)
		}
		if code != http.StatusForbidden {
			return fmt.Errorf("live probe: PROPFIND %s as the probe user: want 403, got %d: a rule of the rights file is too wide", pathOf(segs), code)
		}
	}
	for _, segs := range writes {
		if err := e.writeProbe(ctx, p, segs); err != nil {
			return fmt.Errorf("live probe: %w", err)
		}
	}
	return nil
}

// svcReads: the service user of t reads its busy calendar.
func (e *Env) svcReads(ctx context.Context, m *config.Main, t config.ListEntry) error {
	b, err := os.ReadFile(e.svcCred(t.RadicaleUser))
	if err != nil {
		return fmt.Errorf("service password: %w", err)
	}
	svc, err := newDAV(m, "svc_"+t.RadicaleUser, strings.TrimSuffix(string(b), "\n"))
	if err != nil {
		return err
	}
	if err := svc.login(ctx, false, splitBusy(t)...); err != nil {
		return fmt.Errorf("the service user must read the busy calendar: %w", err)
	}
	return nil
}

func item(segs []string) []string { return append(append([]string{}, segs...), probe.Name) }

var ifNone = map[string]string{"If-None-Match": "*", "Content-Type": "text/calendar; charset=utf-8"}

// writeProbe PUTs the probe item into segs: only 403 is good. A 2xx or a
// 412 (the probe user may write there and an old item exists) means the
// item is removed again, an alert is raised and the probe fails. An item
// the probe created itself (2xx to If-None-Match: *) is deleted with the
// ETag of that PUT, so a rule that lets the probe user write but not read
// does not leave it behind.
func (e *Env) writeProbe(ctx context.Context, p *dav, segs []string) error {
	code, etag, _, err := p.c.Request(ctx, http.MethodPut, item(segs), false, probe.Object(), ifNone)
	if err != nil {
		return err
	}
	if code == http.StatusForbidden {
		return nil
	}
	path := pathOf(segs) + probe.Name
	if code/100 != 2 && code != http.StatusPreconditionFailed {
		return fmt.Errorf("PUT %s as the probe user: want 403, got %d", path, code)
	}
	if code/100 != 2 {
		etag = "" // an old item: only GET tells whether it is ours
	}
	switch derr := p.remove(ctx, segs, etag); {
	case errors.Is(derr, errNotOurs):
		fmt.Fprintf(e.Log, "anarchy-provision: alert probe_write: the probe user could write %s, which holds an item that is not anarchy's probe: kept; fix the rights rule\n", path)
	case derr != nil:
		fmt.Fprintf(e.Log, "anarchy-provision: alert probe_write: the probe user could write %s, and deleting it failed (%v): delete it by hand\n", path, derr)
	default:
		fmt.Fprintf(e.Log, "anarchy-provision: alert probe_write: the probe user could write %s (removed again)\n", path)
	}
	return fmt.Errorf("PUT %s as the probe user: want 403, got %d: a rule of the rights file is too wide", path, code)
}

// errNotOurs: an item under the probe's name that is not anarchy's probe.
var errNotOurs = errors.New(probe.Name + " is not anarchy's probe")

// remove deletes the probe item in segs with If-Match: etag, the ETag of
// the probe's own PUT; without one, a GET gives it, and the item is deleted
// only when it is anarchy's probe (a 412 may be someone else's item).
func (p *dav) remove(ctx context.Context, segs []string, etag string) error {
	if etag == "" {
		code, tag, body, err := p.c.Request(ctx, http.MethodGet, item(segs), false, "", nil)
		switch {
		case err != nil:
			return err
		case code != http.StatusOK || tag == "":
			return fmt.Errorf("GET: status %d", code)
		case !probe.Ours(body):
			return errNotOurs
		}
		etag = tag
	}
	code, _, _, err := p.c.Request(ctx, http.MethodDelete, item(segs), false, "", map[string]string{"If-Match": etag})
	switch {
	case err != nil:
		return err
	case code/100 != 2:
		return fmt.Errorf("DELETE: status %d", code)
	}
	return nil
}

// control: the probe user writes the item into its own collection (201),
// then deletes it, so a probe that gets 403 everywhere cannot pass.
func (p *dav) control(ctx context.Context) error {
	segs := []string{ProbeUser, controlColl}
	if err := p.ensureCalendar(ctx, segs...); err != nil {
		return err
	}
	code, _, _, err := p.c.Request(ctx, http.MethodPut, item(segs), false, probe.Object(), ifNone)
	if err == nil && code == http.StatusPreconditionFailed { // left by a crash
		if err = p.remove(ctx, segs, ""); err == nil {
			code, _, _, err = p.c.Request(ctx, http.MethodPut, item(segs), false, probe.Object(), ifNone)
		}
	}
	switch {
	case err != nil:
		return err
	case code != http.StatusCreated:
		return fmt.Errorf("PUT into its own collection: want 201, got %d", code)
	}
	return p.remove(ctx, segs, "")
}
