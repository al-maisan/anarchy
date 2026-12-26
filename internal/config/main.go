// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config loads and checks the main config, the tenant files and the
// credentials (design 3.6, 3.18, 3.20). Every range and relation is checked
// when loading; a broken main config is an error (core does not start), a
// tenant file that does not fit only switches that tenant off.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/al-maisan/anarchy/internal/fields"
)

// maxFile caps every config file read.
const maxFile = 64 << 10

// Duration is a TOML string such as "30s", "10m", "12h" or "21d".
type Duration time.Duration

// At most 5 digits: 99999d still fits a time.Duration, more would overflow.
var durationRe = regexp.MustCompile(`^([0-9]{1,5})(s|m|h|d)$`)

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	m := durationRe.FindSubmatch(b)
	if m == nil {
		return fmt.Errorf("duration %q: want a number and s, m, h or d", b)
	}
	n, _ := strconv.Atoi(string(m[1])) // durationRe: at most 5 digits
	unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[string(m[2])]
	*d = Duration(time.Duration(n) * unit)
	return nil
}

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Main is the main config (readable by anarchy-core only).
type Main struct {
	PublicBaseURL  string   `toml:"public_base_url"`
	PublicHost     string   `toml:"public_host"`
	SourceURL      string   `toml:"source_url"`
	TrustedProxy   bool     `toml:"trusted_proxy"`
	ClientIPHeader string   `toml:"client_ip_header"`
	VideoHosts     []string `toml:"video_hosts"`

	Radicale struct {
		URL       string `toml:"url"`
		UsersFile string `toml:"users_file"`
	} `toml:"radicale"`

	SMTP struct {
		Host            string `toml:"host"`
		Port            int    `toml:"port"`
		TLS             string `toml:"tls"` // "implicit" or "starttls"
		Sender          string `toml:"sender"`
		MessageIDDomain string `toml:"message_id_domain"`
	} `toml:"smtp"`

	Sync struct {
		Address string `toml:"address"` // host:port of anarchy-api's sync listener
	} `toml:"sync"`

	Mail struct {
		ConfirmDay            int `toml:"confirm_day"`
		TotalDay              int `toml:"total_day"`
		RelayQuotaDay         int `toml:"relay_quota_day"`
		ConfirmsPerAddressDay int `toml:"confirms_per_address_day"`
	} `toml:"mail"`

	Core struct {
		ConfirmLink Duration `toml:"confirm_link"`
		SlotRefresh Duration `toml:"slot_refresh"`
		RunPause    Duration `toml:"run_pause"`
		StateQuota  int      `toml:"state_quota"`
	} `toml:"core"`

	Retention struct {
		Requests    Duration `toml:"requests"`
		Unconfirmed Duration `toml:"unconfirmed"`
	} `toml:"retention"`

	Alerts struct {
		CoreStalled         Duration `toml:"core_stalled"`
		APIUnreachablePulls int      `toml:"api_unreachable_pulls"`
		CalDAVDownRuns      int      `toml:"caldav_down_runs"`
		SMTPDownMails       int      `toml:"smtp_down_mails"`
		BudgetPercent       int      `toml:"budget_percent"`
		StuckRequest        Duration `toml:"stuck_request"`
		DiskPercent         int      `toml:"disk_percent"`
		DiskResolvePercent  int      `toml:"disk_resolve_percent"`
		UnusablePerDay      int      `toml:"unusable_per_day"`
	} `toml:"alerts"`

	// Defaults are the operator's defaults for every tenant setting.
	Defaults Settings `toml:"defaults"`
}

// defaultMain holds the defaults of design 3.14, 3.18 and 3.20.
func defaultMain() Main {
	var m Main
	m.SMTP.Port = 465
	m.SMTP.TLS = "implicit"
	m.Mail.ConfirmDay, m.Mail.TotalDay, m.Mail.RelayQuotaDay, m.Mail.ConfirmsPerAddressDay = 100, 280, 300, 6
	m.Core.ConfirmLink = Duration(30 * time.Minute)
	m.Core.SlotRefresh = Duration(5 * time.Minute)
	m.Core.RunPause = Duration(30 * time.Second)
	m.Core.StateQuota = 150
	m.Retention.Requests = Duration(30 * 24 * time.Hour)
	m.Retention.Unconfirmed = Duration(2 * 24 * time.Hour)
	a := &m.Alerts
	a.CoreStalled, a.APIUnreachablePulls, a.CalDAVDownRuns, a.SMTPDownMails = Duration(10*time.Minute), 5, 3, 3
	a.BudgetPercent, a.StuckRequest, a.DiskPercent, a.DiskResolvePercent, a.UnusablePerDay = 80, Duration(30*time.Minute), 80, 70, 20
	m.Defaults = defaultSettings()
	return m
}

// readFile reads a config file without following a symlink, at most
// maxFile bytes.
func readFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFile {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxFile)
	}
	return b, nil
}

// decode parses TOML onto v (which holds the defaults) and refuses keys
// that v does not know. The library matches keys without case when there
// is no exact match ("Slot_Length" would set slot_length), so every key in
// the file must also be exactly a known one.
func decode(b []byte, v any) error {
	md, err := toml.NewDecoder(bytes.NewReader(b)).Decode(v)
	if err != nil {
		return err
	}
	if u := md.Undecoded(); len(u) > 0 {
		return fmt.Errorf("unknown key %q", u[0].String())
	}
	known := map[string]bool{}
	tomlKeys(reflect.TypeOf(v).Elem(), "", known)
	for _, k := range md.Keys() {
		if !known[k.String()] {
			return fmt.Errorf("unknown key %q (keys are lower case)", k.String())
		}
	}
	return nil
}

// tomlKeys adds the dotted key of every field of t (and of its nested
// tables) to known.
func tomlKeys(t reflect.Type, prefix string, known map[string]bool) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := strings.Split(f.Tag.Get("toml"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		known[prefix+name] = true
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft != reflect.TypeOf(Duration(0)) {
			tomlKeys(ft, prefix+name+".", known)
		}
	}
}

// LoadMain reads and checks the main config.
func LoadMain(path string) (*Main, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, fmt.Errorf("main config: %w", err)
	}
	return ParseMain(b)
}

// ParseMain parses and checks a main config.
func ParseMain(b []byte) (*Main, error) {
	m := defaultMain()
	if err := decode(b, &m); err != nil {
		return nil, fmt.Errorf("main config: %w", err)
	}
	if err := m.check(); err != nil {
		return nil, fmt.Errorf("main config: %w", err)
	}
	return &m, nil
}

func inRange(name string, v, lo, hi int) error {
	if v < lo || v > hi {
		return fmt.Errorf("%s: %d is outside %d..%d", name, v, lo, hi)
	}
	return nil
}

func durRange(name string, d Duration, lo, hi time.Duration) error {
	if d.D() < lo || d.D() > hi {
		return fmt.Errorf("%s: %v is outside %v..%v", name, d.D(), lo, hi)
	}
	return nil
}

// httpsURL checks an absolute https URL without user info, query or
// fragment, and returns it parsed.
func httpsURL(name, s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || strings.ContainsAny(s, "?#") || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return nil, fmt.Errorf("%s: want an https URL without user, query or fragment", name)
	}
	return u, nil
}

// isLoopback reports whether host (no port) is localhost or a loopback IP.
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (m *Main) check() error {
	const day = 24 * time.Hour
	u, err := httpsURL("public_base_url", m.PublicBaseURL)
	if err != nil {
		return err
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("public_base_url: want no path")
	}
	if u.Port() != "" || fields.Hostname(u.Hostname()) != nil {
		return errors.New("public_base_url: want a host name without a port")
	}
	if m.PublicHost != u.Hostname() {
		return errors.New("public_host: must be the host of public_base_url")
	}
	if m.SourceURL != "" {
		if _, err := httpsURL("source_url", m.SourceURL); err != nil {
			return err
		}
	}
	// Per-IP limits are not built yet (#27): a setting that would turn them
	// on is refused, so no config claims a protection that is not there.
	if m.TrustedProxy {
		return errors.New("trusted_proxy: per-IP limits are not built yet (#27); leave it false")
	}
	if m.ClientIPHeader != "" {
		return errors.New("client_ip_header: only for trusted_proxy, not built yet (#27); leave it unset")
	}
	for _, h := range m.VideoHosts {
		if err := fields.Hostname(h); err != nil {
			return fmt.Errorf("video_hosts: %q: %w", h, err)
		}
	}

	ru, err := url.Parse(m.Radicale.URL)
	if err != nil || strings.ContainsAny(m.Radicale.URL, "?#") || ru.Host == "" || ru.User != nil ||
		!(ru.Scheme == "https" || (ru.Scheme == "http" && isLoopback(ru.Hostname()))) {
		return errors.New("radicale.url: want https, or http to a loopback address")
	}
	if !strings.HasPrefix(m.Radicale.UsersFile, "/") || strings.Contains(m.Radicale.UsersFile, "..") {
		return errors.New("radicale.users_file: want an absolute path")
	}

	s := &m.SMTP
	if fields.Hostname(s.Host) != nil && net.ParseIP(s.Host) == nil {
		return errors.New("smtp.host: not a host name or IP address")
	}
	if err := inRange("smtp.port", s.Port, 1, 65535); err != nil {
		return err
	}
	if s.TLS != "implicit" && s.TLS != "starttls" {
		return errors.New(`smtp.tls: want "implicit" or "starttls"`)
	}
	if err := fields.Address(s.Sender); err != nil {
		return fmt.Errorf("smtp.sender: %w", err)
	}
	if err := fields.Hostname(s.MessageIDDomain); err != nil {
		return fmt.Errorf("smtp.message_id_domain: %w", err)
	}

	host, port, err := net.SplitHostPort(m.Sync.Address)
	if err != nil || net.ParseIP(host) == nil {
		return errors.New("sync.address: want <IP>:<port>")
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return errors.New("sync.address: bad port")
	}

	ml := &m.Mail
	for _, c := range []struct {
		name string
		v    int
	}{{"mail.confirm_day", ml.ConfirmDay}, {"mail.total_day", ml.TotalDay}, {"mail.relay_quota_day", ml.RelayQuotaDay}} {
		if c.v < 1 {
			return fmt.Errorf("%s: must be at least 1", c.name)
		}
	}
	if ml.TotalDay > ml.RelayQuotaDay {
		return errors.New("mail.total_day: must not exceed mail.relay_quota_day")
	}
	if ml.ConfirmDay > ml.TotalDay {
		return errors.New("mail.confirm_day: must not exceed mail.total_day")
	}
	if err := inRange("mail.confirms_per_address_day", ml.ConfirmsPerAddressDay, 1, 1000); err != nil {
		return err
	}

	c := &m.Core
	for _, e := range []error{
		durRange("core.confirm_link", c.ConfirmLink, 10*time.Minute, 120*time.Minute),
		durRange("core.slot_refresh", c.SlotRefresh, time.Minute, 10*time.Minute),
		durRange("core.run_pause", c.RunPause, 10*time.Second, 30*time.Second),
		inRange("core.state_quota", c.StateQuota, 50, 2000),
		durRange("retention.requests", m.Retention.Requests, day, 90*day),
		durRange("retention.unconfirmed", m.Retention.Unconfirmed, day, 30*day),
	} {
		if e != nil {
			return e
		}
	}

	a := &m.Alerts
	for _, p := range []struct {
		name string
		ok   bool
	}{
		{"alerts.core_stalled", a.CoreStalled > 0}, {"alerts.api_unreachable_pulls", a.APIUnreachablePulls > 0},
		{"alerts.caldav_down_runs", a.CalDAVDownRuns > 0}, {"alerts.smtp_down_mails", a.SMTPDownMails > 0},
		{"alerts.budget_percent", a.BudgetPercent > 0 && a.BudgetPercent <= 100}, {"alerts.stuck_request", a.StuckRequest > 0},
		{"alerts.disk_percent", a.DiskPercent > 0 && a.DiskPercent <= 100},
		{"alerts.disk_resolve_percent", a.DiskResolvePercent > 0 && a.DiskResolvePercent < a.DiskPercent},
		{"alerts.unusable_per_day", a.UnusablePerDay > 0},
	} {
		if !p.ok {
			return fmt.Errorf("%s: must be positive (percentages at most 100; resolve below fire)", p.name)
		}
	}

	if err := m.Defaults.checkRanges(m); err != nil {
		return fmt.Errorf("defaults: %w", err)
	}
	return nil
}
