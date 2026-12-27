// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

const baseMain = `
public_base_url = "https://book.example.org"
public_host = "book.example.org"
video_hosts = ["meet.example.org"]

[radicale]
url = "http://127.0.0.1:5232"
users_file = "/etc/radicale/users"

[smtp]
host = "smtp.example.org"
port = 465
tls = "implicit"
sender = "booking@example.org"
message_id_domain = "example.org"

[sync]
address = "127.0.0.1:900"
`

// edit applies "old=>new" replacements. With an empty old it adds new:
// top-level keys at the start (in TOML, keys after a [table] belong to that
// table), a new [table] at the end.
func edit(base string, edits ...string) string {
	for _, e := range edits {
		old, new, _ := strings.Cut(e, "=>")
		switch {
		case old == "" && strings.HasPrefix(new, "["):
			base += "\n" + new + "\n"
		case old == "":
			base = new + "\n" + base
		default:
			base = strings.Replace(base, old, new, 1)
		}
	}
	return base
}

// trusted_proxy and client_ip_header come together (design 3.1): the
// header is set exactly when trusted_proxy is true, and is a header name.
func TestTrustedProxy(t *testing.T) {
	for _, ok := range []string{"=>trusted_proxy = false", `=>client_ip_header = ""`, `=>trusted_proxy = true` + "\n" + `client_ip_header = "X-Real-IP"`} {
		if _, err := ParseMain([]byte(edit(baseMain, ok))); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for e, want := range map[string]string{
		`=>trusted_proxy = true`:                                                                 "client_ip_header: set it exactly when trusted_proxy is true",
		`=>client_ip_header = "X-Real-IP"`:                                                       "client_ip_header: set it exactly when trusted_proxy is true",
		`=>trusted_proxy = false` + "\n" + `client_ip_header = "X-Real-IP"`:                      "client_ip_header: set it exactly when trusted_proxy is true",
		`=>trusted_proxy = true` + "\n" + `client_ip_header = " "`:                               "client_ip_header: not a header name",
		`=>trusted_proxy = true` + "\n" + `client_ip_header = "X_Real:IP"`:                       "client_ip_header: not a header name",
		`=>trusted_proxy = true` + "\n" + `client_ip_header = "` + strings.Repeat("a", 65) + `"`: "client_ip_header: not a header name",
	} {
		if _, err := ParseMain([]byte(edit(baseMain, e))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", e, err, want)
		}
	}
}

func TestParseMain(t *testing.T) {
	m, err := ParseMain([]byte(baseMain))
	if err != nil {
		t.Fatal(err)
	}
	if m.Mail.TotalDay != 280 || m.Core.ConfirmLink.D() != 30*time.Minute || m.Defaults.SlotLength.D() != 30*time.Minute {
		t.Fatalf("defaults not applied: %+v", m)
	}
	for _, ok := range []string{
		`url = "http://127.0.0.1:5232"=>url = "https://cal.example.org"`,
		`url = "http://127.0.0.1:5232"=>url = "http://localhost:5232"`,
		`url = "http://127.0.0.1:5232"=>url = "http://[::1]:5232"`,
		`tls = "implicit"=>tls = "starttls"`,
		`public_host = "book.example.org"=>public_host = "book.example.org"` + "\n" + `source_url = "https://git.example.org/anarchy"`,
	} {
		if _, err := ParseMain([]byte(edit(baseMain, ok))); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for name, e := range map[string]string{
		"unknown key":            `=>colour = "blue"`,
		"unknown section key":    `tls = "implicit"=>tls = "implicit"` + "\n" + `user = "x"`,
		"tenant-only key global": `=>title = "x"`,
		"base url http":          `https://book.example.org"=>http://book.example.org"`,
		"base url path":          `https://book.example.org"=>https://book.example.org/x"`,
		"base url port":          `https://book.example.org"=>https://book.example.org:8443"`,
		"public host other":      `public_host = "book.example.org"=>public_host = "x.example.org"`,
		"source url http":        `=>source_url = "http://git.example.org"`,
		"bad video host":         `video_hosts = ["meet.example.org"]=>video_hosts = ["Meet"]`,
		"caldav http remote":     `url = "http://127.0.0.1:5232"=>url = "http://cal.example.org"`,
		"caldav user info":       `url = "http://127.0.0.1:5232"=>url = "https://u:p@cal.example.org"`,
		"users file relative":    `users_file = "/etc/radicale/users"=>users_file = "users"`,
		"users file dotdot":      `users_file = "/etc/radicale/users"=>users_file = "/etc/../users"`,
		"smtp host":              `host = "smtp.example.org"=>host = "smtp"`,
		"smtp port":              `port = 465=>port = 0`,
		"smtp tls":               `tls = "implicit"=>tls = "none"`,
		"sender not bare":        `sender = "booking@example.org"=>sender = "B <booking@example.org>"`,
		"message id domain":      `message_id_domain = "example.org"=>message_id_domain = "localhost"`,
		"sync address":           `address = "127.0.0.1:900"=>address = "api:900"`,
		"sync port":              `address = "127.0.0.1:900"=>address = "127.0.0.1:0"`,
		"total over relay":       `=>[mail]` + "\n" + `total_day = 301`,
		"confirm over total":     `=>[mail]` + "\n" + `confirm_day = 281`,
		"zero confirm":           `=>[mail]` + "\n" + `confirm_day = 0`,
		"confirm link short":     `=>[core]` + "\n" + `confirm_link = "9m"`,
		"confirm link long":      `=>[core]` + "\n" + `confirm_link = "121m"`,
		"refresh":                `=>[core]` + "\n" + `slot_refresh = "11m"`,
		"pause short":            `=>[core]` + "\n" + `run_pause = "9s"`,
		"pause long":             `=>[core]` + "\n" + `run_pause = "31s"`,
		"quota low":              `=>[core]` + "\n" + `state_quota = 49`,
		"quota high":             `=>[core]` + "\n" + `state_quota = 2001`,
		"bad duration":           `=>[core]` + "\n" + `confirm_link = "30 minutes"`,
		"overflowing duration":   `=>[retention]` + "\n" + `requests = "999999d"`,
		"base url bare query":    `https://book.example.org"=>https://book.example.org?"`,
		"base url bare fragment": `https://book.example.org"=>https://book.example.org#"`,
		"caldav bare query":      `url = "http://127.0.0.1:5232"=>url = "https://cal.example.org/?"`,
		"keep requests":          `=>[retention]` + "\n" + `requests = "91d"`,
		"keep unconfirmed":       `=>[retention]` + "\n" + `unconfirmed = "0d"`,
		"alert zero":             `=>[alerts]` + "\n" + `caldav_down_runs = 0`,
		"alert percent":          `=>[alerts]` + "\n" + `budget_percent = 101`,
		"disk resolve":           `=>[alerts]` + "\n" + `disk_resolve_percent = 80`,
		"default slot":           `=>[defaults]` + "\n" + `slot_length = "5m"`,
		"default over global":    `=>[defaults]` + "\n" + `confirms_per_address_day = 7`,
		"default confirm>total":  `=>[defaults]` + "\n" + `confirm_mails_day = 13`,
		"default language":       `=>[defaults]` + "\n" + `language = "de"`,
		"default zone":           `=>[defaults]` + "\n" + `time_zone = "Mars/Olympus"`,
		"default reply to":       `=>[defaults]` + "\n" + `reply_to = "x"`,
		"default notice":         `=>[defaults]` + "\n" + `notice_address = "A <a@example.org>"`,
		"default title":          `=>[defaults]` + "\n" + `title = "a\nb"`,
		"default video":          `=>[defaults]` + "\n" + `video_url_template = "https://other.example.org/{room}"`,
		"key case":               `public_host = "book.example.org"=>Public_Host = "book.example.org"`,
		"table case":             `[smtp]=>[SMTP]`,
		"default key case":       `=>[defaults]` + "\n" + `Slot_Length = "30m"`,
		"not toml":               `=>[smtp`,
	} {
		if _, err := ParseMain([]byte(edit(baseMain, e))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

const baseTenant = `
display_name = "Anna"
title = "Book a call with Anna"
notice_address = "anna@example.org"
time_zone = "Europe/Berlin"

[windows]
mon = ["09:00-12:00", "13:00-17:00"]
`

func checkTenant(t *testing.T, m *Main, toml string, tenants int) error {
	t.Helper()
	s := m.Defaults.ForTenant()
	if err := decode([]byte(toml), &s); err != nil {
		return err
	}
	return s.check(m, tenants)
}

func TestTenantSettings(t *testing.T) {
	m, err := ParseMain([]byte(baseMain))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkTenant(t, m, baseTenant, 1); err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{
		`=>reply_to = "office@example.org"`,
		`=>video_url_template = "https://meet.example.org/{room}"`,
		`=>keep_events = "0d"`,
		`=>max_moves = 0`,
		`=>privacy_host = "Example Hosting"`,
		`time_zone = "Europe/Berlin"=>time_zone = "UTC"`,
		`mon = ["09:00-12:00", "13:00-17:00"]=>mon = ["00:00-24:00"]`,
	} {
		if err := checkTenant(t, m, edit(baseTenant, ok), 1); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for name, e := range map[string]string{
		"unknown key":         `=>colour = "red"`,
		"key case":            `=>Slot_Length = "30m"`,
		"key case duplicate":  `=>slot_length = "30m"` + "\n" + `SLOT_LENGTH = "240m"`,
		"window key case":     `mon = [=>Mon = [`,
		"operator key":        `=>state_quota = 100`,
		"no display name":     `display_name = "Anna"=>`,
		"long title":          `title = "Book a call with Anna"=>title = "` + strings.Repeat("x", 61) + `"`,
		"title newline":       `title = "Book a call with Anna"=>title = "a\nb"`,
		"title bidi":          `title = "Book a call with Anna"=>title = "a\u202eb"`,
		"notice not bare":     `notice_address = "anna@example.org"=>notice_address = "Anna <anna@example.org>"`,
		"reply to bad":        `=>reply_to = "x"`,
		"privacy long":        `=>privacy_host = "` + strings.Repeat("x", 61) + `"`,
		"zone missing":        `time_zone = "Europe/Berlin"=>`,
		"zone local":          `time_zone = "Europe/Berlin"=>time_zone = "Local"`,
		"zone unknown":        `time_zone = "Europe/Berlin"=>time_zone = "Mars/Olympus"`,
		"zone abbrev":         `time_zone = "Europe/Berlin"=>time_zone = "CET"`,
		"window format":       `"09:00-12:00"=>"9:00-12:00"`,
		"window backwards":    `"09:00-12:00"=>"12:00-09:00"`,
		"window empty":        `"09:00-12:00"=>"09:00-09:00"`,
		"window overlap":      `"13:00-17:00"=>"11:00-17:00"`,
		"window 24 start":     `"09:00-12:00"=>"24:00-24:00"`,
		"slot short":          `=>slot_length = "9m"`,
		"slot long":           `=>slot_length = "241m"`,
		"buffer":              `=>buffer = "121m"`,
		"notice":              `=>min_notice = "31d"`,
		"horizon short":       `=>horizon = "0d"`,
		"horizon long":        `=>horizon = "366d"`,
		"horizon hours":       `=>horizon = "36h"`,
		"move notice":         `=>move_notice = "31d"`,
		"seconds":             `=>buffer = "90s"`,
		"keep events":         `=>keep_events = "366d"`,
		"keep events hours":   `=>keep_events = "36h"`,
		"max moves":           `=>max_moves = 6`,
		"per address":         `=>confirms_per_address_day = 11`,
		"future bookings":     `=>future_bookings_per_address = 21`,
		"share low":           `=>booking_share_percent = 9`,
		"share high":          `=>booking_share_percent = 101`,
		"per day":             `=>bookings_per_day = 0`,
		"per week":            `=>bookings_per_week = 0`,
		"confirm over total":  `=>confirm_mails_day = 13`,
		"video host":          `=>video_url_template = "https://other.example.org/{room}"`,
		"video http":          `=>video_url_template = "http://meet.example.org/{room}"`,
		"video two rooms":     `=>video_url_template = "https://meet.example.org/{room}/{room}"`,
		"video no room":       `=>video_url_template = "https://meet.example.org/fixed"`,
		"video room in host":  `=>video_url_template = "https://{room}.meet.example.org/"`,
		"video room in query": `=>video_url_template = "https://meet.example.org/x?r={room}"`,
		"video fragment":      `=>video_url_template = "https://meet.example.org/{room}#x"`,
		"video port":          `=>video_url_template = "https://meet.example.org:8443/{room}"`,
		"video user":          `=>video_url_template = "https://u@meet.example.org/{room}"`,
	} {
		if err := checkTenant(t, m, edit(baseTenant, e), 1); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A booking's event cannot outlive its request state (design 3.5 step 7):
// keep_events above retention.requests is refused, naming both, in the
// tenant file and in the operator defaults; 0 (keep) is always allowed.
func TestKeepEventsRetention(t *testing.T) {
	m, err := ParseMain([]byte(baseMain))
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{`=>keep_events = "30d"`, `=>keep_events = "0d"`} {
		if err := checkTenant(t, m, edit(baseTenant, ok), 1); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	const rule = "keep_events (31d) must not exceed retention.requests (30d)"
	if err := checkTenant(t, m, edit(baseTenant, `=>keep_events = "31d"`), 1); err == nil || !strings.Contains(err.Error(), rule) {
		t.Errorf("tenant: %v", err)
	}
	_, err = ParseMain([]byte(edit(baseMain, `=>[retention]`+"\n"+`requests = "36h"`)))
	if err == nil || !strings.Contains(err.Error(), "keep_events (30d) must not exceed retention.requests (1.5d)") {
		t.Errorf("defaults: %v", err)
	}
	if _, err := ParseMain([]byte(edit(baseMain, `=>[retention]`+"\n"+`requests = "36h"`+"\n"+`[defaults]`+"\n"+`keep_events = "1d"`))); err != nil {
		t.Errorf("defaults within: %v", err)
	}
}

// The files retention must keep for the limits fit the state quota
// (design 3.20): bookings_per_week + mails_day at the quota is refused,
// naming all three, in the tenant file and in the operator defaults; one
// less passes.
func TestKeepRuleFitsQuota(t *testing.T) {
	m, err := ParseMain([]byte(baseMain))
	if err != nil {
		t.Fatal(err)
	}
	q, mails := m.Core.StateQuota, m.Defaults.MailsDay
	if err := checkTenant(t, m, edit(baseTenant, fmt.Sprintf("=>bookings_per_week = %d", q-mails-1)), 1); err != nil {
		t.Errorf("one below: %v", err)
	}
	rule := fmt.Sprintf("bookings_per_week (%d) + mails_day (%d) must be below core.state_quota (%d)", q-mails, mails, q)
	if err := checkTenant(t, m, edit(baseTenant, fmt.Sprintf("=>bookings_per_week = %d", q-mails)), 1); err == nil || !strings.Contains(err.Error(), rule) {
		t.Errorf("tenant at the quota: %v", err)
	}
	def := func(week int) string {
		return edit(baseMain, `=>[core]`+"\nstate_quota = 50", fmt.Sprintf("=>[defaults]\nbookings_per_week = %d", week))
	}
	_, err = ParseMain([]byte(def(50 - mails)))
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("bookings_per_week (%d) + mails_day (%d) must be below core.state_quota (50)", 50-mails, mails)) {
		t.Errorf("defaults at the quota: %v", err)
	}
	if _, err := ParseMain([]byte(def(49 - mails))); err != nil {
		t.Errorf("defaults one below: %v", err)
	}
}

// The video URL template follows the event writer's URL rule (#76): only
// printable ASCII, or every booking of the tenant would fail at the event
// write and stay in booking.
func TestVideoTemplateASCII(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	for _, path := range []string{"r\u00e4um/", "a%20b/x y/", `a\u2028/`, `a\u0085/`, `a\t/`, `a\u007f/`, `a\u0000/`} { // TOML escapes reach the check
		tn := edit(baseTenant, `=>video_url_template = "https://meet.example.org/`+path+`{room}"`)
		if err := checkTenant(t, m, tn, 1); err == nil || !strings.Contains(err.Error(), "video_url_template: only printable ASCII") {
			t.Errorf("%q: %v", path, err)
		}
	}
	if err := checkTenant(t, m, edit(baseTenant, `=>video_url_template = "https://meet.example.org/r%C3%A4um/{room}"`), 1); err != nil {
		t.Errorf("percent-encoded path: %v", err)
	}
}

const allDays = `tue = ["00:00-24:00"]
wed = ["00:00-24:00"]
thu = ["00:00-24:00"]
fri = ["00:00-24:00"]
sat = ["00:00-24:00"]
sun = ["00:00-24:00"]`

// Operator defaults for tenant texts are checked and inherited; move_notice
// unset means the minimum notice, an explicit 0 stays 0.
func TestDefaultsAndMoveNotice(t *testing.T) {
	m, err := ParseMain([]byte(edit(baseMain, `=>[defaults]`+"\n"+`time_zone = "Europe/Vienna"`+"\n"+`reply_to = "office@example.org"`)))
	if err != nil {
		t.Fatal(err)
	}
	s := m.Defaults.ForTenant()
	if err := decode([]byte(strings.Replace(baseTenant, `time_zone = "Europe/Berlin"`, "", 1)), &s); err != nil {
		t.Fatal(err)
	}
	if err := s.check(m, 1); err != nil || s.TimeZone != "Europe/Vienna" || s.ReplyTo != "office@example.org" {
		t.Fatalf("inherited defaults: %v %q %q", err, s.TimeZone, s.ReplyTo)
	}
	if got := s.MoveNoticeOrMin().D(); got != 12*time.Hour {
		t.Errorf("unset move_notice = %v, want the minimum notice", got)
	}
	s = m.Defaults.ForTenant()
	if err := decode([]byte(edit(baseTenant, `=>move_notice = "0m"`)), &s); err != nil {
		t.Fatal(err)
	}
	if got := s.MoveNoticeOrMin().D(); got != 0 {
		t.Errorf("explicit move_notice 0m = %v, want 0", got)
	}
}

// 10-minute slots all day for 365 days (52,560 slots) are refused, for the
// slot size (design 3.20).
func TestTenMinuteSlotsAllYear(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	tn := edit(baseTenant, `mon = ["09:00-12:00", "13:00-17:00"]=>mon = ["00:00-24:00"]`+"\n"+allDays,
		"=>slot_length = \"10m\"\nhorizon = \"365d\"")
	if err := checkTenant(t, m, tn, 1); err == nil || !strings.Contains(err.Error(), "public data") {
		t.Fatalf("want a refusal for the slot size, got %v", err)
	}
}

// The slot-size limit, just below and just above: 48 slots a day (10-minute
// slots, 8 hours), so at most 24 runs a day, over horizon+1 days; at most
// 5,120 runs fit.
func TestSlotSizeLimit(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	week := strings.ReplaceAll(allDays, "00:00-24:00", "09:00-17:00")
	tenant := func(h string) string {
		return edit(baseTenant, `mon = ["09:00-12:00", "13:00-17:00"]=>mon = ["09:00-17:00"]`+"\n"+week,
			"=>slot_length = \"10m\"\nhorizon = \""+h+"\"")
	}
	if err := checkTenant(t, m, tenant("212d"), 1); err != nil { // 24 × 213 = 5,112, + 8 for DST
		t.Errorf("just below the limit: %v", err)
	}
	if err := checkTenant(t, m, tenant("213d"), 1); err == nil || !strings.Contains(err.Error(), "public data") { // 24 × 214 = 5,136
		t.Errorf("just above the limit: want a refusal for the slot size, got %v", err)
	}
}

// The two DST hours count: 30 slots a day (15 runs) over 341 days is 5,115
// runs, which fits only without them (+8).
func TestSlotSizeDST(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	week := strings.ReplaceAll(allDays, "00:00-24:00", "09:00-14:00")
	tenant := func(h string) string {
		return edit(baseTenant, `mon = ["09:00-12:00", "13:00-17:00"]=>mon = ["09:00-14:00"]`+"\n"+week,
			"=>slot_length = \"10m\"\nhorizon = \""+h+"\"")
	}
	if err := checkTenant(t, m, tenant("340d"), 1); err == nil || !strings.Contains(err.Error(), "runs of slots") {
		t.Errorf("with the DST hours: want a refusal, got %v", err)
	}
	if err := checkTenant(t, m, tenant("339d"), 1); err != nil { // 15 × 340 + 8 = 5,108
		t.Errorf("339 days: %v", err)
	}
}

// Windows of one slot each give one run per slot, not one per two (#76):
// 48 such windows a day for 120 days is about 5,800 runs, over the limit,
// though the slots alone (5,808) would pass the old two-slots-a-run bound.
func TestOneSlotWindows(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	var ws []string
	for h := 0; h < 24; h++ {
		ws = append(ws, fmt.Sprintf(`"%02d:00-%02d:15"`, h, h), fmt.Sprintf(`"%02d:30-%02d:45"`, h, h))
	}
	list := "[" + strings.Join(ws, ", ") + "]"
	week := strings.ReplaceAll(allDays, `["00:00-24:00"]`, list)
	tenant := func(h string) string {
		return edit(baseTenant, `mon = ["09:00-12:00", "13:00-17:00"]=>mon = `+list+"\n"+week,
			"=>slot_length = \"10m\"\nhorizon = \""+h+"\"")
	}
	if err := checkTenant(t, m, tenant("120d"), 1); err == nil || !strings.Contains(err.Error(), "runs of slots") {
		t.Errorf("one-slot windows: want a refusal for the slot size, got %v", err)
	}
	if err := checkTenant(t, m, tenant("100d"), 1); err != nil { // 48 × 101 = 4,848
		t.Errorf("one-slot windows, 100 days: %v", err)
	}
}

// The quarter rule applies from 4 tenants on (design 3.18).
func TestQuarterRule(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain)) // total 280, confirm 100
	big := edit(baseTenant, "=>mails_day = 71\nconfirm_mails_day = 4")
	if err := checkTenant(t, m, big, 3); err != nil {
		t.Errorf("3 tenants: %v", err)
	}
	if err := checkTenant(t, m, big, 4); err == nil {
		t.Error("4 tenants, total over a quarter: accepted")
	}
	if err := checkTenant(t, m, edit(baseTenant, "=>confirm_mails_day = 26\nmails_day = 70"), 4); err == nil {
		t.Error("4 tenants, confirm over a quarter: accepted")
	}
	if err := checkTenant(t, m, edit(baseTenant, "=>confirm_mails_day = 25\nmails_day = 70"), 4); err != nil {
		t.Errorf("4 tenants at a quarter: %v", err)
	}
}

// A reserved name fits the pattern but is not a tenant name (design 3.16).
func TestValidTenantName(t *testing.T) {
	for n, want := range map[string]bool{"api": false, "anna-k7q2x9": true, "abc": true, "apis": true, "xapi": true, "api-k7q2x9": true,
		"ap": false, "API": false, "api/": false, " api": false, "api\n": false, strings.Repeat("a", 31): false} {
		if got := ValidTenantName(n); got != want {
			t.Errorf("ValidTenantName(%q) = %v, want %v", n, got, want)
		}
	}
}

// Every top-level path of the example Caddyfile whose first segment fits the
// name pattern is reserved, and every reserved name is such a path (design
// 3.16): a new route like /status/* fails here until it is reserved.
func TestReservedPaths(t *testing.T) {
	b, err := os.ReadFile("../../examples/caddy/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	// The site block's own directives sit at one tab; their path arguments
	// are the top-level routes. Nested lines (root, rewrite) and comments
	// are not routes.
	seen := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(l, "\t") || strings.HasPrefix(l, "\t\t") || strings.HasPrefix(l, "\t#") {
			continue
		}
		for _, f := range strings.Fields(l) {
			if seg, ok := strings.CutPrefix(f, "/"); ok {
				seg, _, _ = strings.Cut(seg, "/")
				seen[seg] = true
			}
		}
	}
	if !seen["api"] || !seen["_"] {
		t.Fatalf("parse found %v, want api and _", seen)
	}
	for seg := range seen {
		if nameRe.MatchString(seg) && !reserved[seg] {
			t.Errorf("top-level path /%s/ fits the tenant name pattern but is not reserved", seg)
		}
	}
	for n := range reserved {
		if !seen[n] {
			t.Errorf("reserved name %q is no top-level path of the Caddyfile", n)
		}
	}
}

// listOf is a tenant list of active tenants with managed accounts.
func listOf(names ...string) *TenantList {
	l := &TenantList{V: 1}
	for _, n := range names {
		l.Tenants = append(l.Tenants, ListEntry{Name: n, Status: StatusActive, RadicaleUser: n, AccountManaged: true, BusyCollection: n + "/calendar"})
	}
	return l
}

func TestLoadTenants(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	dir := t.TempDir()
	write := func(n, s string) { os.WriteFile(filepath.Join(dir, n), []byte(s), 0o644) }
	write("anna-k7q2x9.toml", baseTenant)
	write("bob-a1b2c3.toml", edit(baseTenant, `=>slot_length = "5m"`))
	write("del-d4e5f6.toml", baseTenant)
	write("add-g7h8i9.toml", "not toml at all [")
	write("lost-j1k2l3.toml", baseTenant) // a tenant name, not in the list
	// A bad file name is not a tenant (#101), even with good content.
	for _, n := range []string{"Bad_Name", "Bad", "", "ab", strings.Repeat("a", 31), "a\x1b[31mb", "ann\u0430-k7q2x9", "api"} {
		write(n+".toml", baseTenant)
	}
	write("notes.txt", "ignored")
	os.Symlink(filepath.Join(dir, "anna-k7q2x9.toml"), filepath.Join(dir, "link-abc123.toml"))
	list := listOf("anna-k7q2x9", "bob-a1b2c3", "link-abc123", "none-m4n5o6", "del-d4e5f6", "add-g7h8i9")
	list.Entry("del-d4e5f6").Status = StatusDeleting
	list.Entry("add-g7h8i9").Status = StatusAdding
	set, err := LoadTenants(dir, list, m)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".toml", "Bad.toml", "Bad_Name.toml", "a\x1b[31mb.toml", strings.Repeat("a", 31) + ".toml", "ab.toml", "ann\u0430-k7q2x9.toml", "api.toml"}; !slices.Equal(set.BadNames, want) {
		t.Errorf("bad names %q, want %q", set.BadNames, want)
	}
	if !slices.Equal(set.Unlisted, []string{"lost-j1k2l3.toml"}) || !slices.Equal(set.Adding, []string{"add-g7h8i9"}) {
		t.Errorf("unlisted %q, adding %q", set.Unlisted, set.Adding)
	}
	got := map[string]string{}
	for _, tn := range set.Tenants {
		got[tn.Name] = fmt.Sprint(tn.Err)
		if tn.Entry != *list.Entry(tn.Name) {
			t.Errorf("%s: entry %+v", tn.Name, tn.Entry)
		}
	}
	want := map[string]string{"anna-k7q2x9": "<nil>", "bob-a1b2c3": "slot_length", "link-abc123": "symbolic links",
		"none-m4n5o6": "no such file", "del-d4e5f6": "being deleted"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for n, w := range want {
		if !strings.Contains(got[n], w) {
			t.Errorf("%s: %s, want %s", n, got[n], w)
		}
	}
	if _, err := LoadTenants(filepath.Join(dir, "none"), list, m); err == nil {
		t.Error("missing directory: no error")
	}
}

// The quarter rule counts every tenant of the list and every other file.
func TestLoadTenantsQuarterCount(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	dir := t.TempDir()
	big := edit(baseTenant, `=>mails_day = 71`) // > 280/4
	os.WriteFile(filepath.Join(dir, "anna-k7q2x9.toml"), []byte(big), 0o644)
	for n, l := range map[int]*TenantList{
		1: listOf("anna-k7q2x9"),
		4: listOf("anna-k7q2x9", "b-111111", "c-222222", "d-333333"),
	} {
		if n == 4 {
			l.Entry("d-333333").Status = StatusAdding
		}
		set, err := LoadTenants(dir, l, m)
		if err != nil {
			t.Fatal(err)
		}
		if e := set.Tenants[0].Err; (n == 4) != (e != nil && strings.Contains(e.Error(), "quarter")) {
			t.Errorf("%d tenants: %v", n, e)
		}
	}
	os.WriteFile(filepath.Join(dir, "x-1.toml"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "Bad.toml"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "lost-j1k2l3.toml"), nil, 0o644)
	set, _ := LoadTenants(dir, listOf("anna-k7q2x9"), m) // 1 listed + 3 other files
	if e := set.Tenants[0].Err; e == nil || !strings.Contains(e.Error(), "quarter") {
		t.Errorf("unlisted and bad files not counted: %v", e)
	}
}

// One tenant's value never changes the defaults or another tenant.
func TestTenantsShareNothing(t *testing.T) {
	m, err := ParseMain([]byte(edit(baseMain, `=>[defaults]`+"\n"+`move_notice = "12h"`)))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "aaa-111111.toml"), []byte(edit(baseTenant, `=>move_notice = "1h"`)), 0o644)
	os.WriteFile(filepath.Join(dir, "bbb-222222.toml"), []byte(baseTenant), 0o644)
	set, err := LoadTenants(dir, listOf("aaa-111111", "bbb-222222"), m)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]time.Duration{}
	for _, tn := range set.Tenants {
		if tn.Err != nil {
			t.Fatalf("%s: %v", tn.Name, tn.Err)
		}
		got[tn.Name] = tn.Settings.MoveNoticeOrMin().D()
	}
	if got["aaa-111111"] != time.Hour || got["bbb-222222"] != 12*time.Hour || m.Defaults.MoveNoticeOrMin().D() != 12*time.Hour {
		t.Errorf("got %v, defaults %v", got, m.Defaults.MoveNoticeOrMin().D())
	}
	if len(m.Defaults.Windows.Mon) != 0 {
		t.Error("a tenant's windows reached the defaults")
	}
}

func TestLoadMain(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "anarchy.toml")
	os.WriteFile(p, []byte(baseMain), 0o600)
	if _, err := LoadMain(p); err != nil {
		t.Fatal(err)
	}
	os.Symlink(p, filepath.Join(dir, "link.toml"))
	if _, err := LoadMain(filepath.Join(dir, "link.toml")); err == nil {
		t.Error("symlink: loaded")
	}
	big := filepath.Join(dir, "big.toml")
	os.WriteFile(big, append([]byte(baseMain), bytes.Repeat([]byte("# x\n"), maxFile/4)...), 0o600)
	if _, err := LoadMain(big); err == nil {
		t.Error("oversized file: loaded")
	}
	if _, err := LoadMain(filepath.Join(dir, "none.toml")); err == nil {
		t.Error("missing file: loaded")
	}
}

func credDir(t *testing.T, skip string, extra map[string]string) string {
	return credDirSkip(t, []string{skip}, extra)
}

func credDirSkip(t *testing.T, skip []string, extra map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	k := strings.Repeat("k", keySize)
	files := map[string]string{
		"master_1": k, "master_3": k, "nomail.key": k, "sync.key": k,
		"smtp.user": "booking\n", "smtp.password": "pw\n", "radicale_svc_anna-k7q2x9": "secret\n",
	}
	for n, v := range extra {
		files[n] = v
	}
	for n, v := range files {
		if !slices.Contains(skip, n) {
			os.WriteFile(filepath.Join(dir, n), []byte(v), 0o400)
		}
	}
	return dir
}

func TestCredentials(t *testing.T) {
	c, err := LoadCoreCredentials(credDir(t, "", nil), false)
	if err != nil {
		t.Fatal(err)
	}
	if c.Current != 3 || len(c.Epochs()) != 2 || c.SMTPUser != "booking" || c.Service["anna-k7q2x9"] != "secret" {
		t.Fatalf("got %+v", c)
	}
	k := strings.Repeat("k", keySize)
	if _, err := LoadCoreCredentials(credDir(t, "", map[string]string{"master_4": k, "master_5": k}), true); err != nil {
		t.Errorf("four keys during replace-all: %v", err)
	}
	for name, d := range map[string]string{
		"no nomail":        credDir(t, "nomail.key", nil),
		"no sync":          credDir(t, "sync.key", nil),
		"no smtp password": credDir(t, "smtp.password", nil),
		"short key":        credDir(t, "", map[string]string{"master_2": "short"}),
		"empty key":        credDir(t, "", map[string]string{"sync.key": ""}),
		"long key":         credDir(t, "", map[string]string{"nomail.key": k + "x"}),
		"four keys":        credDir(t, "", map[string]string{"master_4": k, "master_5": k}),
		"no master":        credDirSkip(t, []string{"master_1", "master_3"}, nil),
		"empty master":     credDir(t, "", map[string]string{"master_3": ""}),
		"symlink":          credLink(t),
		"two lines":        credDir(t, "", map[string]string{"smtp.user": "a\nb\n"}),
		"empty password":   credDir(t, "", map[string]string{"smtp.password": "\n"}),
		"unknown file":     credDir(t, "", map[string]string{"api.token": "x"}),
		"epoch zero":       credDir(t, "", map[string]string{"master_0": k}),
		"old master name":  credDir(t, "", map[string]string{"master.9": strings.Repeat("k", keySize)}),
	} {
		if _, err := LoadCoreCredentials(d, false); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// A credential that does not load is refused with its rule; the error
// names the file but never its path. For a service password it is a
// ServiceError: the tenant apart from the cause, which names no tenant.
func TestCredentialErrors(t *testing.T) {
	k := strings.Repeat("k", keySize)
	const svc = "radicale_svc_anna-k7q2x9"
	for name, c := range map[string]struct {
		extra map[string]string
		want  string
		user  string // set: a ServiceError of this user
	}{
		"short key":           {map[string]string{"master_3": "short"}, "credential master_3: want exactly 32 bytes", ""},
		"long key":            {map[string]string{"nomail.key": k + "x"}, "credential nomail.key: want exactly 32 bytes", ""},
		"two lines":           {map[string]string{"smtp.user": "a\nb\n"}, "credential smtp.user: want one non-empty line", ""},
		"empty password":      {map[string]string{"smtp.password": "\n"}, "credential smtp.password: want one non-empty line", ""},
		"service: empty":      {map[string]string{svc: ""}, "credential " + svc + ": want one non-empty line", "anna-k7q2x9"},
		"service: two lines":  {map[string]string{svc: "a\nb\n"}, "credential " + svc + ": want one non-empty line", "anna-k7q2x9"},
		"service: NUL":        {map[string]string{svc: "a\x00b\n"}, "credential " + svc + ": want one non-empty line", "anna-k7q2x9"},
		"service: too large":  {map[string]string{svc: strings.Repeat("a", 4097)}, "credential " + svc + ": unreadable or too large", "anna-k7q2x9"},
		"service: other user": {map[string]string{"radicale_svc_bob-a1b2c3": "\n"}, "credential radicale_svc_bob-a1b2c3: want one non-empty line", "bob-a1b2c3"},
	} {
		dir := credDir(t, "", c.extra)
		_, err := LoadCoreCredentials(dir, false)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: %v, want %q", name, err, c.want)
			continue
		}
		se, ok := errors.AsType[*ServiceError](err)
		if ok != (c.user != "") || ok && (se.User != c.user || strings.Contains(se.Err.Error(), c.user) || strings.Contains(se.Err.Error(), "radicale")) {
			t.Errorf("%s: ServiceError %v %+v, want user %q and a cause without it", name, ok, se, c.user)
		}
	}
	// A file that cannot be opened: the cause, never the path.
	dir := credDir(t, "", nil)
	for _, n := range []string{"sync.key", svc} {
		os.Remove(filepath.Join(dir, n))
		os.Symlink(filepath.Join(dir, "master_1"), filepath.Join(dir, n))
		_, err := LoadCoreCredentials(dir, false)
		if err == nil || !strings.HasPrefix(err.Error(), "credential "+n+": cannot open: ") || strings.Contains(err.Error(), dir) || !errors.Is(err, syscall.ELOOP) {
			t.Errorf("%s as a symlink: %v, want \"cannot open\" with the cause and without the path", n, err)
		}
		os.Remove(filepath.Join(dir, n))
		os.WriteFile(filepath.Join(dir, n), []byte(k), 0o400)
	}
	if b, err := NoMailKey(dir); err != nil || string(b) != k {
		t.Errorf("NoMailKey: %q %v", b, err)
	}
}

// credLink is a credential dir whose sync.key is a symlink.
func credLink(t *testing.T) string {
	dir := credDir(t, "sync.key", nil)
	real := filepath.Join(t.TempDir(), "sync.key")
	os.WriteFile(real, []byte(strings.Repeat("k", keySize)), 0o400)
	os.Symlink(real, filepath.Join(dir, "sync.key"))
	return dir
}

func TestSource(t *testing.T) {
	m, _ := ParseMain([]byte(baseMain))
	if s, err := m.Source(buildinfo.Info{Version: "v1", Commit: "abc"}); err != nil || s != upstream+"/tree/abc" {
		t.Errorf("clean build: %q %v", s, err)
	}
	if _, err := m.Source(buildinfo.Info{Version: "v1", Commit: "abc", Modified: true}); err == nil {
		t.Error("modified build without source_url: accepted")
	}
	if _, err := m.Source(buildinfo.Info{Version: "v1", Commit: "unknown", Modified: true}); err == nil {
		t.Error("build without VCS info and without source_url: accepted")
	}
	m.SourceURL = "https://git.example.org/anarchy"
	if s, err := m.Source(buildinfo.Info{Modified: true}); err != nil || s != m.SourceURL {
		t.Errorf("modified build with source_url: %q %v", s, err)
	}
}

// The shipped examples load and fit each other.
func TestExamples(t *testing.T) {
	m, err := LoadMain("../../examples/anarchy.toml")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../examples/tenant.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkTenant(t, m, string(b), 1); err != nil {
		t.Fatal(err)
	}
}

func FuzzParseMain(f *testing.F) {
	f.Add([]byte(baseMain))
	f.Add([]byte(edit(baseMain, `=>[defaults]`+"\n"+`slot_length = "10m"`)))
	f.Fuzz(func(t *testing.T, b []byte) {
		if m, err := ParseMain(b); err == nil && m.Mail.TotalDay > m.Mail.RelayQuotaDay {
			t.Fatal("accepted a total above the relay quota")
		}
	})
}

// The api rate limits (design 3.18, 3.20): operator defaults 10/10/5/5/5
// per minute, a tenant may override each within 1..syncapi.GlobalRate, and
// the five add up to at most syncapi.TenantRateSum. The same rules hold for
// the operator defaults ([defaults]) and for a tenant file.
func TestRates(t *testing.T) {
	m, err := ParseMain([]byte(baseMain))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Defaults.Rates(); got != (syncapi.Rates{Book: 10, Confirm: 10, Cancel: 5, Reschedule: 5, NoMail: 5}) {
		t.Errorf("defaults: %+v", got)
	}
	s := m.Defaults.ForTenant()
	if err := decode([]byte(edit(baseTenant, "=>rate_book = 15", "=>rate_nomail = 1")), &s); err != nil || s.Rates() != (syncapi.Rates{Book: 15, Confirm: 10, Cancel: 5, Reschedule: 5, NoMail: 1}) {
		t.Errorf("tenant override: %+v %v", s.Rates(), err)
	}
	if err := checkTenant(t, m, edit(baseTenant, "=>rate_book = 15"), 1); err != nil { // the sum at 40
		t.Errorf("sum 40: %v", err)
	}
	for e, want := range map[string]string{
		"=>rate_book = 0":        "rate_book: 0 is outside 1..100",
		"=>rate_confirm = 101":   "rate_confirm: 101 is outside 1..100",
		"=>rate_cancel = -1":     "rate_cancel: -1 is outside 1..100",
		"=>rate_reschedule = 0":  "rate_reschedule: 0 is outside 1..100",
		"=>rate_nomail = 0":      "rate_nomail: 0 is outside 1..100",
		"=>rate_book = 16":       "rate_*: the five rates add up to 41 per minute; at most 40",
		"=>rate_reschedule = 30": "rate_*: the five rates add up to 60 per minute; at most 40",
	} {
		if err := checkTenant(t, m, edit(baseTenant, e), 1); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("tenant %q: got %v, want %q", e, err, want)
		}
		if _, err := ParseMain([]byte(edit(baseMain, "=>[defaults]\n"+strings.TrimPrefix(e, "=>")))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("defaults %q: got %v, want %q", e, err, want)
		}
	}
}
