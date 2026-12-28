// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
)

const (
	passChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	passLen   = 32 // design 3.17
	// ProbeUser is the probe's Radicale user (design 3.17). The underscore
	// keeps it out of the tenant names; it is never a tenant.
	ProbeUser = "anarchy_probe"
)

// password draws 32 characters of A-Z a-z 0-9 without bias.
func (e *Env) password() (string, error) {
	out := make([]byte, 0, passLen)
	var b [1]byte
	for len(out) < passLen {
		if _, err := io.ReadFull(e.Rand, b[:]); err != nil {
			return "", fmt.Errorf("random: %w", err)
		}
		if b[0] < 248 { // 248 = 4 * 62
			out = append(out, passChars[b[0]%62])
		}
	}
	return string(out), nil
}

// usersLine is login:bcrypt(pass) (Radicale's autodetect or bcrypt).
func usersLine(login, pass string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("bcrypt: %w", err)
	}
	return login + ":" + string(h), nil
}

// radicaleURL is Radicale's URL for the helper: on this host only (its
// sandbox allows no other address).
func radicaleURL(m *config.Main) (string, error) {
	u, err := url.Parse(m.Radicale.URL)
	if err != nil {
		return "", errors.New("radicale.url: does not parse")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", errors.New("radicale.url: the helper reaches only a Radicale on this host (a loopback address)")
	}
	return m.Radicale.URL, nil
}

// dav is one Radicale login.
type dav struct {
	c    *caldav.Client
	user string
}

func newDAV(m *config.Main, user, pass string) (*dav, error) {
	u, err := radicaleURL(m)
	if err != nil {
		return nil, err
	}
	c, err := caldav.NewClient(u, user, pass)
	if err != nil {
		return nil, err
	}
	return &dav{c: c, user: user}, nil
}

const propfind0 = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`

// stat is PROPFIND with depth 0 on a collection: its status.
func (d *dav) stat(ctx context.Context, segs ...string) (int, error) {
	code, _, _, err := d.c.Request(ctx, "PROPFIND", segs, true, propfind0, map[string]string{"Depth": "0", "Content-Type": "application/xml; charset=utf-8"})
	return code, err
}

// ensureCalendar makes the calendar collection segs unless it is there.
func (d *dav) ensureCalendar(ctx context.Context, segs ...string) error {
	code, err := d.stat(ctx, segs...)
	switch {
	case err != nil:
		return err
	case code == http.StatusMultiStatus:
		return nil
	case code != http.StatusNotFound:
		return fmt.Errorf("PROPFIND %s as %s: status %d", pathOf(segs), d.user, code)
	}
	code, _, _, err = d.c.Request(ctx, "MKCALENDAR", segs, true, "", nil)
	switch {
	case err != nil:
		return err
	case code != http.StatusCreated:
		return fmt.Errorf("MKCALENDAR %s as %s: status %d", pathOf(segs), d.user, code)
	}
	return nil
}

// login checks that d can log in: a PROPFIND of segs answers 207 (or 404
// where missing is allowed), never 401.
func (d *dav) login(ctx context.Context, missingOK bool, segs ...string) error {
	code, err := d.stat(ctx, segs...)
	switch {
	case err != nil:
		return err
	case code == http.StatusMultiStatus, missingOK && code == http.StatusNotFound:
		return nil
	case code == http.StatusUnauthorized, code == http.StatusInternalServerError:
		// Radicale 3.5.3: plain or md5 answers 401; autodetect without a
		// bcrypt line at its start answers 500.
		return fmt.Errorf("login as %s failed (%d): a wrong password, or Radicale cannot check bcrypt lines; that needs htpasswd_encryption autodetect or bcrypt, the Python bcrypt module, and (autodetect) a bcrypt line in the users file when it starts, e.g. the operator's own (htpasswd -B), then a restart", d.user, code)
	}
	return fmt.Errorf("PROPFIND %s as %s: status %d", pathOf(segs), d.user, code)
}

func pathOf(segs []string) string {
	p := ""
	for _, s := range segs {
		p += s + "/"
	}
	return p
}

// step runs after each step of add and resume: tests stop there.
func (e *Env) step(name string) error {
	if e.hook != nil {
		return e.hook(name)
	}
	return nil
}

func (e *Env) svcCred(user string) string {
	return filepath.Join(e.Etc, "credentials", "radicale", "svc_"+user)
}

// complete runs every step of tenant add after the list entry (design
// 3.17): users lines → first login → bookings → service password →
// default config → active. Each step checks what exists, so after a crash
// `tenant add <name> --resume` runs it again; passwords are made again.
func (e *Env) complete(ctx context.Context, m *config.Main, l *config.TenantList, name string) error {
	t := *l.Entry(name)
	u := t.RadicaleUser
	svcPass, err := e.password()
	if err != nil {
		return err
	}
	set := map[string]string{}
	if set["svc_"+u], err = usersLine("svc_"+u, svcPass); err != nil {
		return err
	}
	var tenantPass string
	if t.AccountManaged {
		if tenantPass, err = e.password(); err != nil {
			return err
		}
		if set[u], err = usersLine(u, tenantPass); err != nil {
			return err
		}
	}
	ed, err := editUsers(m.Radicale.UsersFile, set)
	if err != nil {
		return err
	}
	if err := e.step("users"); err != nil {
		return err
	}
	svc, err := newDAV(m, "svc_"+u, svcPass)
	if err != nil {
		return err
	}
	e.printRules(t)
	if err := e.firstLogin(ctx, m, t, tenantPass, svc); err != nil {
		if rerr := ed.restore(); rerr != nil {
			fmt.Fprintf(e.Log, "anarchy-provision: alert users_file: test login failed and the old users file could not be put back (%v); its copy is %s\n", rerr, ed.backup)
		} else {
			fmt.Fprintf(e.Log, "anarchy-provision: alert users_file: test login failed; the old users file is back\n")
		}
		return fmt.Errorf("tenant %s: %w (the tenant stays in status adding; run tenant add %s --resume after the fix)", name, err, name)
	}
	ed.done()
	if err := e.step("first-login"); err != nil {
		return err
	}
	if err := svc.ensureCalendar(ctx, u, "bookings"); err != nil {
		return fmt.Errorf("tenant %s: bookings: %w", name, err)
	}
	if err := e.step("bookings"); err != nil {
		return err
	}
	if err := core.WriteAtomic(filepath.Dir(e.svcCred(u)), filepath.Base(e.svcCred(u)), []byte(svcPass+"\n"), 0o600, -1); err != nil {
		return fmt.Errorf("tenant %s: service password: %w", name, err)
	}
	if err := e.step("service-password"); err != nil {
		return err
	}
	switch _, err := os.Lstat(e.file(name)); {
	case errors.Is(err, os.ErrNotExist):
		if err := core.WriteAtomic(e.tenants(), name+".toml", emptyTenant(name), 0o640, e.Gid); err != nil {
			return fmt.Errorf("tenant %s: default config: %w", name, err)
		}
	case err != nil:
		return err
	}
	if err := e.step("config"); err != nil {
		return err
	}
	l.Entry(name).Status = config.StatusActive
	if err := e.writeList(l); err != nil {
		return fmt.Errorf("tenant %s: %w", name, err)
	}
	e.printAdded(t, tenantPass)
	if !t.AccountManaged {
		e.warm(ctx, t, svc)
	}
	return nil
}

// warmLimit bounds both reads of the warm inside tenant add
// --existing-user: the helper's unit stops after 10 minutes.
var warmLimit = 4 * time.Minute // a var for tests

// warm reads an existing user's busy calendar and bookings as the service
// user, so that core's first reads find Radicale's cache warm, and prints
// the busy calendar's size against the guideline (design 3.17). It never
// fails the add: a cut read only says to run warm.
func (e *Env) warm(ctx context.Context, t config.ListEntry, svc *dav) {
	ctx, cancel := context.WithTimeout(ctx, warmLimit) // both reads
	defer cancel()
	c := svc.c.WithLimit(warmLimit)
	n, err := c.Count(ctx, splitBusy(t))
	if err == nil {
		_, err = c.Count(ctx, []string{t.RadicaleUser, "bookings"})
	}
	if err != nil {
		fmt.Fprintf(e.Out, "  calendars not warmed (%v): run anarchyctl warm --tenant %s\n", err, t.Name)
		return
	}
	fmt.Fprintf(e.Out, "  busy calendar size: %d items\n", n)
	if n > caldav.SizeGuideline {
		fmt.Fprintf(e.Out, "  the busy calendar is above the guideline of %d items: a read can pass its cap while a phone syncs; use a smaller calendar as busy calendar or delete old events (design 3.17)\n", caldav.SizeGuideline)
	}
}

// firstLogin: for a new account the tenant logs in (Radicale makes its
// home) and its calendar is made; then the service user must read the
// busy calendar.
func (e *Env) firstLogin(ctx context.Context, m *config.Main, t config.ListEntry, tenantPass string, svc *dav) error {
	u := t.RadicaleUser
	if t.AccountManaged {
		d, err := newDAV(m, u, tenantPass)
		if err != nil {
			return err
		}
		if err := d.login(ctx, false, u); err != nil {
			return err
		}
		if err := d.ensureCalendar(ctx, u, "calendar"); err != nil {
			return err
		}
	}
	if err := svc.login(ctx, false, splitBusy(t)...); err != nil {
		return fmt.Errorf("the service user must read the busy calendar: %w", err)
	}
	return nil
}

func splitBusy(t config.ListEntry) []string {
	return []string{t.RadicaleUser, t.BusyCollection[len(t.RadicaleUser)+1:]}
}

// Resume is `tenant add <name> --resume`: every step again for a tenant
// left in status adding.
func (e *Env) Resume(name string) error {
	if !config.ValidTenantName(name) {
		return fmt.Errorf("%+q: not a tenant name", name)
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
	t := l.Entry(name)
	switch {
	case t == nil:
		return fmt.Errorf("tenant %s: not in the tenant list", name)
	case t.Status != config.StatusAdding:
		return fmt.Errorf("tenant %s: status %s; --resume is only for status adding", name, t.Status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), RunLimit)
	defer cancel()
	if err := e.liveProbe(ctx, m, l, ""); err != nil {
		return err
	}
	return e.complete(ctx, m, l, name)
}
