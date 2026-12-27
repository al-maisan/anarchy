// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/al-maisan/anarchy/internal/fields"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// Settings are the settings of one tenant. In the main config ([defaults])
// they are the operator's defaults; a tenant file sets its own values on top
// of them, within the same ranges (design 3.20).
type Settings struct {
	DisplayName      string  `toml:"display_name"`
	Title            string  `toml:"title"`
	NoticeAddress    string  `toml:"notice_address"`
	ReplyTo          string  `toml:"reply_to"` // "" = the sender address
	TimeZone         string  `toml:"time_zone"`
	Language         string  `toml:"language"`
	PrivacyHost      string  `toml:"privacy_host"` // who hosts the page, for the privacy note
	VideoURLTemplate string  `toml:"video_url_template"`
	Windows          Windows `toml:"windows"`

	SlotLength Duration  `toml:"slot_length"`
	Buffer     Duration  `toml:"buffer"`
	MinNotice  Duration  `toml:"min_notice"`
	Horizon    Duration  `toml:"horizon"`
	MoveNotice *Duration `toml:"move_notice"` // unset = the minimum notice
	KeepEvents Duration  `toml:"keep_events"` // 0 = keep

	MaxMoves                 int `toml:"max_moves"`
	ConfirmsPerAddressDay    int `toml:"confirms_per_address_day"`
	FutureBookingsPerAddress int `toml:"future_bookings_per_address"`
	BookingSharePercent      int `toml:"booking_share_percent"`
	BookingsPerDay           int `toml:"bookings_per_day"`
	BookingsPerWeek          int `toml:"bookings_per_week"`
	ConfirmMailsDay          int `toml:"confirm_mails_day"`
	MailsDay                 int `toml:"mails_day"`

	// Api rate limits per POST route, per minute (design 3.18, 3.20).
	RateBook       int `toml:"rate_book"`
	RateConfirm    int `toml:"rate_confirm"`
	RateCancel     int `toml:"rate_cancel"`
	RateReschedule int `toml:"rate_reschedule"`
	RateNoMail     int `toml:"rate_nomail"`
}

// Windows are the weekly booking windows in the tenant's time zone, e.g.
// mon = ["09:00-12:00", "13:00-17:00"].
type Windows struct {
	Mon []string `toml:"mon"`
	Tue []string `toml:"tue"`
	Wed []string `toml:"wed"`
	Thu []string `toml:"thu"`
	Fri []string `toml:"fri"`
	Sat []string `toml:"sat"`
	Sun []string `toml:"sun"`
}

func defaultSettings() Settings {
	return Settings{
		Language:                 "en",
		SlotLength:               Duration(30 * time.Minute),
		Buffer:                   Duration(10 * time.Minute),
		MinNotice:                Duration(12 * time.Hour),
		Horizon:                  Duration(21 * 24 * time.Hour),
		KeepEvents:               Duration(30 * 24 * time.Hour),
		MaxMoves:                 2,
		ConfirmsPerAddressDay:    3,
		FutureBookingsPerAddress: 2,
		BookingSharePercent:      50,
		BookingsPerDay:           10,
		BookingsPerWeek:          30,
		ConfirmMailsDay:          4,
		MailsDay:                 12,
		RateBook:                 10,
		RateConfirm:              10,
		RateCancel:               5,
		RateReschedule:           5,
		RateNoMail:               5,
	}
}

// Rates are the tenant's api rate limits, as pushed to the api.
func (s *Settings) Rates() syncapi.Rates {
	return syncapi.Rates{Book: s.RateBook, Confirm: s.RateConfirm, Cancel: s.RateCancel, Reschedule: s.RateReschedule, NoMail: s.RateNoMail}
}

// Size cap of a tenant's public data (design 3.4): slots plus public config.
const (
	publicDataMax = 64 << 10
	// publicConfigMax bounds the public config: its texts are at most 60
	// characters each and the privacy note is a fixed text.
	publicConfigMax = 4 << 10
	// bytesPerRun is the size of one run of the slot encoding (design 3.5).
	bytesPerRun = 12
	textMax     = 60
)

var windowRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])-(([01][0-9]|2[0-3]):[0-5][0-9]|24:00)$`)

// minutes parses "HH:MM" (also "24:00").
func minutes(s string) int {
	var h, m int
	_, _ = fmt.Sscanf(s, "%d:%d", &h, &m) // the caller checked s with windowRe
	return h*60 + m
}

// days returns the windows per weekday, Sunday first, as minute ranges.
func (w Windows) days() ([7][][2]int, error) {
	var out [7][][2]int
	for d, list := range [7][]string{w.Sun, w.Mon, w.Tue, w.Wed, w.Thu, w.Fri, w.Sat} {
		for _, s := range list {
			if !windowRe.MatchString(s) {
				return out, fmt.Errorf("window %q: want HH:MM-HH:MM", s)
			}
			a, b := minutes(s[:5]), minutes(s[6:])
			if a >= b {
				return out, fmt.Errorf("window %q: ends before it starts", s)
			}
			out[d] = append(out[d], [2]int{a, b})
		}
		sort.Slice(out[d], func(i, j int) bool { return out[d][i][0] < out[d][j][0] })
		for i := 1; i < len(out[d]); i++ {
			if out[d][i][0] < out[d][i-1][1] {
				return out, errors.New("windows of one day overlap")
			}
		}
	}
	return out, nil
}

// Days returns the windows per weekday, Sunday first, as [start, end)
// minutes of the day, sorted and checked.
func (w Windows) Days() ([7][][2]int, error) { return w.days() }

// maxRuns is an upper bound of the runs in the encoded slots (design 3.5)
// over the horizon: a window of k slots gives at most (k+1)/2 runs (every
// second slot taken), so windows of one slot each give one run per slot.
// It takes the most runs in horizon+1 consecutive days (today counts), over
// every start weekday, plus the runs of an hour of slots for each of the at
// most two days a year that are 25 hours long (DST).
func maxRuns(days [7][][2]int, slot time.Duration, horizon time.Duration) int {
	per := [7]int{}
	for d, ws := range days {
		for _, w := range ws {
			per[d] += ((w[1]-w[0])/int(slot.Minutes()) + 1) / 2
		}
	}
	n := int(horizon.Hours()/24) + 1
	best := 0
	for start := 0; start < 7; start++ {
		sum := 0
		for i := 0; i < n; i++ {
			sum += per[(start+i)%7]
		}
		best = max(best, sum)
	}
	return best + (2*60/int(slot.Minutes())+1)/2 + 2 // the two DST hours: their slots, and a split run each
}

// ForTenant returns a copy of the operator defaults that a tenant file may
// be decoded onto: nothing in it is shared with the defaults (the decoder
// writes through pointers), and the windows are empty, since they are never
// inherited (a new tenant offers no slots until its hours are set, 3.6).
func (s Settings) ForTenant() Settings {
	if s.MoveNotice != nil {
		d := *s.MoveNotice
		s.MoveNotice = &d
	}
	s.Windows = Windows{}
	return s
}

// MoveNoticeOrMin is the notice for moving: move_notice, or the minimum
// notice when it is not set (design 3.20).
func (s *Settings) MoveNoticeOrMin() Duration {
	if s.MoveNotice != nil {
		return *s.MoveNotice
	}
	return s.MinNotice
}

// checkRanges checks every setting that has a range or a form, and every
// text field that is set. For the operator defaults that is all: a default
// that would make a tenant fail is a broken main config.
func (s *Settings) checkRanges(m *Main) error {
	const day = 24 * time.Hour
	for _, e := range []error{
		durRange("slot_length", s.SlotLength, 10*time.Minute, 240*time.Minute),
		durRange("buffer", s.Buffer, 0, 120*time.Minute),
		durRange("min_notice", s.MinNotice, 0, 30*day),
		durRange("horizon", s.Horizon, day, 365*day),
		durRange("move_notice", s.MoveNoticeOrMin(), 0, 30*day),
		inRange("max_moves", s.MaxMoves, 0, 5),
		inRange("confirms_per_address_day", s.ConfirmsPerAddressDay, 1, 10),
		inRange("future_bookings_per_address", s.FutureBookingsPerAddress, 1, 20),
		inRange("booking_share_percent", s.BookingSharePercent, 10, 100),
		inRange("bookings_per_day", s.BookingsPerDay, 1, 1<<20),
		inRange("bookings_per_week", s.BookingsPerWeek, 1, 1<<20),
		inRange("confirm_mails_day", s.ConfirmMailsDay, 1, 1<<20),
		inRange("mails_day", s.MailsDay, 1, 1<<20),
		inRange("rate_book", s.RateBook, 1, syncapi.GlobalRate),
		inRange("rate_confirm", s.RateConfirm, 1, syncapi.GlobalRate),
		inRange("rate_cancel", s.RateCancel, 1, syncapi.GlobalRate),
		inRange("rate_reschedule", s.RateReschedule, 1, syncapi.GlobalRate),
		inRange("rate_nomail", s.RateNoMail, 1, syncapi.GlobalRate),
	} {
		if e != nil {
			return e
		}
	}
	for _, d := range []Duration{s.SlotLength, s.Buffer, s.MinNotice, s.Horizon, s.MoveNoticeOrMin(), s.KeepEvents} {
		if d.D()%time.Minute != 0 {
			return errors.New("durations must be whole minutes")
		}
	}
	if s.Horizon.D()%day != 0 {
		return errors.New("horizon: want whole days")
	}
	if k := s.KeepEvents.D(); k != 0 && (k < day || k > 365*day || k%day != 0) {
		return errors.New("keep_events: want 0 (keep) or 1d..365d")
	}
	if k, r := s.KeepEvents.D(), m.Retention.Requests.D(); k > r {
		// Core finds and checks a booking's event only through its request
		// state, so the event cannot outlive it (design 3.5 step 7).
		return fmt.Errorf("keep_events (%gd) must not exceed retention.requests (%gd): set keep_events = \"0d\" to keep the events", k.Hours()/24, r.Hours()/24)
	}
	if s.Language != "en" {
		return errors.New(`language: only "en" is shipped`)
	}
	if s.ConfirmsPerAddressDay > m.Mail.ConfirmsPerAddressDay {
		return errors.New("confirms_per_address_day: must not exceed mail.confirms_per_address_day")
	}
	if err := s.Rates().Check(); err != nil {
		return fmt.Errorf("rate_*: %w", err)
	}
	if s.ConfirmMailsDay > s.MailsDay {
		return errors.New("confirm_mails_day: must not exceed mails_day")
	}
	if s.BookingsPerWeek+s.MailsDay >= m.Core.StateQuota {
		// Retention keeps the files the limits still count (design 3.20):
		// about a week of bookings and a day of mails must fit the quota.
		return fmt.Errorf("bookings_per_week (%d) + mails_day (%d) must be below core.state_quota (%d)", s.BookingsPerWeek, s.MailsDay, m.Core.StateQuota)
	}
	days, err := s.Windows.days()
	if err != nil {
		return err
	}
	if n := maxRuns(days, s.SlotLength.D(), s.Horizon.D()); n*bytesPerRun+publicConfigMax > publicDataMax {
		return fmt.Errorf("windows, slot_length and horizon give up to %d runs of slots, more than fit the %d KB of public data", n, publicDataMax>>10)
	}
	if s.VideoURLTemplate != "" {
		if err := checkVideoTemplate(s.VideoURLTemplate, m.VideoHosts); err != nil {
			return fmt.Errorf("video_url_template: %w", err)
		}
	}
	return s.checkTexts(false)
}

// checkTexts checks the text and address fields. With required, the ones a
// tenant must have are required; otherwise only the ones that are set are
// checked.
func (s *Settings) checkTexts(required bool) error {
	for _, t := range []struct {
		name, v string
		req     bool
	}{{"display_name", s.DisplayName, true}, {"title", s.Title, true}, {"privacy_host", s.PrivacyHost, false}} {
		if t.v == "" && !(required && t.req) {
			continue
		}
		if err := fields.Text(t.v, textMax); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
	}
	for _, a := range []struct {
		name, v string
		req     bool
	}{{"notice_address", s.NoticeAddress, true}, {"reply_to", s.ReplyTo, false}} {
		if a.v == "" && !(required && a.req) {
			continue
		}
		if err := fields.Address(a.v); err != nil {
			return fmt.Errorf("%s: %w", a.name, err)
		}
	}
	if s.TimeZone == "" && !required {
		return nil
	}
	if s.TimeZone == "" || s.TimeZone == "Local" || !strings.Contains(s.TimeZone, "/") && s.TimeZone != "UTC" {
		return errors.New("time_zone: want an IANA zone such as Europe/Berlin")
	}
	if _, err := time.LoadLocation(s.TimeZone); err != nil {
		return errors.New("time_zone: unknown zone")
	}
	return nil
}

// checkVideoTemplate: https, exactly one {room}, in the path, a host from
// the operator's list (design 3.3).
func checkVideoTemplate(t string, hosts []string) error {
	if !fields.PrintableASCII(t) {
		return errors.New("only printable ASCII (the event writer's rule): no space, no control or non-ASCII character")
	}
	if strings.Count(t, "{room}") != 1 {
		return errors.New("want exactly one {room}")
	}
	const room = "aaaaaaaaaaaaaaaaaaaaaaaaaa" // the form of a room name
	u, err := httpsURL("video_url_template", strings.Replace(t, "{room}", room, 1))
	if err != nil {
		return err
	}
	if !strings.Contains(u.Path, room) || strings.Contains(u.Host, room) {
		return errors.New("{room} must be in the path")
	}
	for _, h := range hosts {
		if u.Host == h {
			return nil
		}
	}
	return errors.New("host is not in video_hosts")
}

// check checks a tenant's full settings: the ranges and the texts and
// fields only a tenant has. tenants is the number of tenants, for the
// quarter rule of the mail budgets (design 3.18).
func (s *Settings) check(m *Main, tenants int) error {
	if err := s.checkRanges(m); err != nil {
		return err
	}
	if err := s.checkTexts(true); err != nil {
		return err
	}
	if tenants >= 4 {
		if s.MailsDay > m.Mail.TotalDay/4 {
			return errors.New("mails_day: more than a quarter of mail.total_day")
		}
		if s.ConfirmMailsDay > m.Mail.ConfirmDay/4 {
			return errors.New("confirm_mails_day: more than a quarter of mail.confirm_day")
		}
	}
	return nil
}

// Tenant is one tenant of the tenant list after loading its file; Name is
// always a tenant name. Err is set when the file does not fit or the
// tenant is being deleted; that tenant's page is then off (paused with
// reason config) while the others run.
type Tenant struct {
	Name     string
	Entry    ListEntry
	Settings Settings
	Err      error
}

// TenantSet is what LoadTenants found.
type TenantSet struct {
	// Tenants are the tenants of the list with status active or deleting,
	// sorted by name.
	Tenants []Tenant
	// Adding are the tenants whose tenant add has not finished: no page.
	Adding []string
	// Unlisted are the tenant files whose name is a tenant name but not in
	// the tenant list: no page.
	Unlisted []string
	// BadNames are the tenant files whose name is not a tenant name: not
	// read, no page. Untrusted: print them escaped, never log them.
	BadNames []string
}

var nameRe = regexp.MustCompile(`^[a-z0-9-]{3,30}$`)

// reserved are the names that fit nameRe but are top-level paths of the
// proxy or the web app (design 3.16): /api/ goes to anarchy-api, so a tenant
// named api could never get its page. TestReservedPaths ties this set to
// the example Caddyfile.
var reserved = map[string]bool{"api": true}

// ValidTenantName reports whether n is a tenant name (design 3.16): it fits
// nameRe and is not reserved.
func ValidTenantName(n string) bool { return nameRe.MatchString(n) && !reserved[n] }

// CheckTenantFile checks the bytes of a tenant file as core would load
// them; tenants is the number of tenants, for the quarter rule.
func CheckTenantFile(b []byte, m *Main, tenants int) (Settings, error) {
	s := m.Defaults.ForTenant()
	if len(b) > maxFile {
		return s, fmt.Errorf("larger than %d bytes", maxFile)
	}
	if err := decode(b, &s); err != nil {
		return s, err
	}
	return s, s.check(m, tenants)
}

// LoadTenantFile reads and checks the tenant file at path: a regular file,
// not a symlink, at most 64 KB.
func LoadTenantFile(path string, m *Main, tenants int) (Settings, error) {
	b, err := readFile(path)
	if err != nil {
		return m.Defaults.ForTenant(), err
	}
	return CheckTenantFile(b, m, tenants)
}

// LoadTenants reads the tenant file in dir of each tenant of the list with
// status active or deleting (design 3.17). Only an unreadable directory is
// an error; a missing or broken file sets that tenant's Err. The quarter
// rule counts every tenant of the list and every other file (the stricter
// choice).
func LoadTenants(dir string, list *TenantList, m *Main) (*TenantSet, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("tenant files: %w", err)
	}
	set := &TenantSet{}
	for _, e := range entries {
		n, ok := strings.CutSuffix(e.Name(), ".toml")
		switch {
		case !ok:
		case !ValidTenantName(n):
			set.BadNames = append(set.BadNames, e.Name())
		case list.Entry(n) == nil:
			set.Unlisted = append(set.Unlisted, e.Name())
		}
	}
	count := len(list.Tenants) + len(set.Unlisted) + len(set.BadNames)
	for _, e := range list.Tenants {
		if e.Status == StatusAdding {
			set.Adding = append(set.Adding, e.Name)
			continue
		}
		t := Tenant{Name: e.Name, Entry: e, Settings: m.Defaults.ForTenant()}
		t.Settings, t.Err = LoadTenantFile(filepath.Join(dir, e.Name+".toml"), m, count)
		if t.Err == nil && e.Status == StatusDeleting {
			t.Err = errors.New("being deleted")
		}
		set.Tenants = append(set.Tenants, t)
	}
	sort.Slice(set.Tenants, func(i, j int) bool { return set.Tenants[i].Name < set.Tenants[j].Name })
	return set, nil
}
