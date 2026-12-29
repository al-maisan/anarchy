// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/coreapp"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/slots"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// etcDir holds the main config, the tenant files and the replace-all
// record (design 3.6, 3.21); tests point it elsewhere.
var etcDir = "/etc/anarchy"

// runCore is one anarchy-core run (design 3.5, 3.16), a oneshot started by
// anarchy-core.timer. Credentials come from $CREDENTIALS_DIRECTORY, the
// state from $STATE_DIRECTORY (the unit's StateDirectory=). A broken main
// config or credentials stop it; a broken tenant file only switches that
// page off. A run that finds the lock held exits with success: the other
// run does the work (#12).
func runCore(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: anarchy core")
		return exitUsage
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "anarchy core:", err)
		return 1
	}
	state, creds := os.Getenv("STATE_DIRECTORY"), os.Getenv("CREDENTIALS_DIRECTORY")
	if !filepath.IsAbs(state) || strings.Contains(state, ":") || !filepath.IsAbs(creds) {
		return fail(errors.New("STATE_DIRECTORY (one path) and CREDENTIALS_DIRECTORY must be absolute paths"))
	}
	boot, err := core.NewBoot(os.Getenv("ANARCHY_BOOT_ID")) // for the holds of killed runs (design 3.16)
	if err != nil {
		return fail(err)
	}
	unlock, err := core.Lock(filepath.Join(state, "lock"))
	if errors.Is(err, core.ErrLocked) {
		fmt.Fprintln(stdout, "anarchy core: another run holds the lock")
		return exitOK
	}
	if err != nil {
		return fail(err)
	}
	defer unlock()
	app, err := loadCore(state, creds)
	if err != nil {
		return fail(labelled(creds, err))
	}
	app.Log, app.Boot = stdout, boot
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	r, err := app.Run(ctx)
	if err != nil {
		return fail(err)
	}
	status := func(err error) string {
		if err != nil {
			return "failed"
		}
		return "ok"
	}
	fmt.Fprintf(stdout, "anarchy core: run: pulled %d (unusable %d, over cap %d, pull %s), turns %d (errors %d), push %s, send %s\n",
		r.Pull.Added, r.Pull.Unusable, r.Pull.OverCap, status(r.PullErr), r.Turns, r.TurnErrs, status(r.PushErr), status(r.SendErr))
	// Faults the run line has no place for; counts only, like the rest.
	// No alert kind exists for them (design 3.14), so the lines do not say
	// "alert"; the README names them.
	if r.Unreadable > 0 {
		fmt.Fprintf(stdout, "anarchy core: incoming: %d copies cannot be read or removed\n", r.Unreadable)
	}
	if r.TempErr != nil {
		fmt.Fprintln(stdout, "anarchy core: temp files of a killed run: not all removed")
	}
	return exitOK
}

var errUnknownCred = errors.New("credentials: an unknown file (`anarchy check` names it)")

// labelled is err for core's log, which never names a tenant (design
// 3.14): a service password that does not load is reported under the
// tenant's label, without the file's name, and an unknown file without its
// name (it can hold a tenant name). `anarchy check` prints the names.
func labelled(credDir string, err error) error {
	if _, ok := errors.AsType[*config.UnknownFileError](err); ok { // _: its name must not reach the log
		return errUnknownCred
	}
	se, ok := errors.AsType[*config.ServiceError](err)
	if !ok {
		return err
	}
	label := "a tenant (no label: the never-mail key does not load)"
	if k, kerr := config.NoMailKey(credDir); kerr == nil {
		if nm, kerr := keys.NewNoMail(k); kerr == nil {
			label = nm.Label(se.User)
		}
	}
	return fmt.Errorf("%s: service password: %w", label, se.Err)
}

// loadCore reads the config, the tenant files and the credentials and
// builds the run's parts.
func loadCore(state, credDir string) (*coreapp.App, error) {
	m, err := config.LoadMain(filepath.Join(etcDir, "anarchy.toml"))
	if err != nil {
		return nil, err
	}
	if _, err := m.Source(buildinfo.Get()); err != nil {
		return nil, err
	}
	_, err = os.Lstat(filepath.Join(etcDir, "replace-all"))
	replaceAll := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	cr, err := config.LoadCoreCredentials(credDir, replaceAll)
	if err != nil {
		return nil, err
	}
	list, err := config.LoadTenantList(filepath.Join(etcDir, "tenants.list"))
	if err != nil {
		return nil, err
	}
	set, err := config.LoadTenants(filepath.Join(etcDir, "tenants"), list, m)
	if err != nil {
		return nil, err
	}
	// The summary could never be pushed: no page and no mail would work.
	// Tenants being added and files without a page count too (stricter),
	// though they are not in the summary.
	if n := len(set.Tenants) + len(set.Adding) + len(set.Unlisted) + len(set.BadNames); n > syncapi.MaxTenants {
		return nil, fmt.Errorf("tenants and tenant files: %d, at most %d", n, syncapi.MaxTenants)
	}
	nm, err := keys.NewNoMail(cr.NoMail)
	if err != nil {
		return nil, err
	}
	sc, err := syncapi.NewClient(m.Sync.Address, cr.Sync, syncapi.NewCounter(filepath.Join(state, "sync-counter")))
	if err != nil {
		return nil, err
	}
	app := &coreapp.App{
		StateDir:      state,
		BaseURL:       strings.TrimSuffix(m.PublicBaseURL, "/"),
		Host:          m.PublicHost,
		IDDomain:      m.SMTP.MessageIDDomain,
		Refresh:       m.Core.SlotRefresh.D(),
		Quota:         m.Core.StateQuota,
		SMTPDownAfter: m.Alerts.SMTPDownMails,
		Retain:        booking.Retention{Requests: m.Retention.Requests.D(), Unconfirmed: m.Retention.Unconfirmed.D()},
		Sync:          sc,
		Relay: &mail.Relay{Host: m.SMTP.Host, Port: m.SMTP.Port, Implicit: m.SMTP.TLS == "implicit",
			User: cr.SMTPUser, Password: cr.SMTPPassword, HeloName: m.SMTP.MessageIDDomain},
		DNS:      &net.Resolver{PreferGo: true},
		NoMail:   nm,
		Now:      time.Now,
		NewID:    keys.NewRequestID,
		BadFiles: set.BadNames,
		Unlisted: set.Unlisted,
		Adding:   set.Adding,
		Limits: coreapp.Limits{ConfirmDay: m.Mail.ConfirmDay, TotalDay: m.Mail.TotalDay, AddressDay: m.Mail.ConfirmsPerAddressDay,
			UnreadConfirmDay: m.Defaults.ConfirmMailsDay, UnreadTotalDay: m.Defaults.MailsDay,
			TrustedProxy: m.TrustedProxy, ClientIPHeader: m.ClientIPHeader},
	}
	for _, t := range set.Tenants {
		app.Tenants = append(app.Tenants, coreTenant(m, cr, t))
	}
	coreapp.Sorted(app.Tenants)
	return app, nil
}

// coreTenant builds one tenant; what does not fit sets Err (page off).
// Its Radicale user comes from the tenant list (design 3.17): the service
// user is svc_<user>, the collections are the busy calendar of the list and
// <user>/bookings.
func coreTenant(m *config.Main, cr *config.Credentials, ct config.Tenant) *coreapp.Tenant {
	t := &coreapp.Tenant{Name: ct.Name, Err: ct.Err, Settings: ct.Settings}
	if t.Err != nil {
		return t
	}
	s := &ct.Settings
	loc, err := time.LoadLocation(s.TimeZone)
	if err != nil {
		t.Err = errors.New("time zone not found")
		return t
	}
	days, err := s.Windows.Days()
	if err != nil {
		t.Err = err
		return t
	}
	user := ct.Entry.RadicaleUser
	pass, ok := cr.Service[user]
	if !ok {
		t.Err = errors.New("no service password")
		return t
	}
	cal, err := caldav.NewClient(m.Radicale.URL, "svc_"+user, pass)
	if err != nil {
		t.Err = err
		return t
	}
	t.Cal = cal
	t.Book = booking.Tenant{
		Name: ct.Name, Title: s.Title, DisplayName: s.DisplayName, Sender: m.SMTP.Sender,
		Busy: ct.Entry.BusyCollection, Bookings: user + "/bookings",
		Params: slots.Params{Loc: loc, Days: days, Slot: s.SlotLength.D(), Buffer: s.Buffer.D(),
			MinNotice: s.MinNotice.D(), Horizon: s.Horizon.D()},
		ConfirmLifetime: m.Core.ConfirmLink.D(),
		VideoTemplate:   s.VideoURLTemplate,
		MaxMoves:        s.MaxMoves,
		MoveNotice:      s.MoveNoticeOrMin().D(),
		Masters:         keys.Masters(cr.Masters),
		Epoch:           cr.Current,
		Caps: booking.Caps{ConfirmsPerAddressDay: s.ConfirmsPerAddressDay, FutureBookingsPerAddress: s.FutureBookingsPerAddress,
			SharePercent: s.BookingSharePercent, PerDay: s.BookingsPerDay, PerWeek: s.BookingsPerWeek},
	}
	return t
}
