// SPDX-License-Identifier: AGPL-3.0-or-later

package keys

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func markFields() MarkFields {
	s := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	return MarkFields{ID: id, Email: "g@example.org", Start: s, End: s.Add(30 * time.Minute), Sequence: 1, Generation: 2,
		RescheduleCount: 1, Name: "Guest", VideoURL: "https://meet.example.org/abc", Organizer: "booking@example.org", Note: "hi"}
}

// The mark changes when any covered field changes (design 3.21).
func TestMarkCoversEveryField(t *testing.T) {
	tk, _ := Masters{1: k(1)}.TenantKey(1, "anna-k7q2x9")
	base := markFields()
	m0, err := Mark(tk, 1, base)
	if err != nil || !VerifyMark(tk, m0, base) {
		t.Fatalf("own mark: %q %v", m0, err)
	}
	v := reflect.ValueOf(&base).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := base
		fv := reflect.ValueOf(&f).Elem().Field(i)
		switch x := fv.Interface().(type) {
		case string:
			if v.Type().Field(i).Name == "ID" {
				fv.SetString("1f8fad5b-d9cb-469f-a165-70867728950e")
			} else {
				fv.SetString(x + "x")
			}
		case uint64:
			fv.SetUint(x + 1)
		case time.Time:
			fv.Set(reflect.ValueOf(x.Add(time.Minute)))
		default:
			t.Fatalf("field %s of a type the test does not change", v.Type().Field(i).Name)
		}
		if VerifyMark(tk, m0, f) {
			t.Errorf("changing %s keeps the mark valid", v.Type().Field(i).Name)
		}
	}
	other, _ := Masters{1: k(2)}.TenantKey(1, "anna-k7q2x9")
	if VerifyMark(other, m0, base) {
		t.Error("mark verifies under another key")
	}
	for _, bad := range []string{"", "1", "0." + m0[2:], "01." + m0[2:], "x." + m0[2:], m0 + "=", m0[:len(m0)-1], strings.Replace(m0, ".", ":", 1), "+1." + m0[2:], " 1." + m0[2:], m0 + "\n", m0[:20] + "\r\n" + m0[20:]} {
		if VerifyMark(tk, bad, base) {
			t.Errorf("malformed mark %q verifies", bad)
		}
	}
	if e, ok := MarkEpoch("12." + m0[2:]); !ok || e != 12 {
		t.Errorf("epoch: %d %v", e, ok)
	}
	if _, err := Mark(tk, 0, base); err == nil || err.Error() != "mark: bad epoch" {
		t.Errorf("epoch 0: %v", err)
	}
	noID := base
	noID.ID = "not-an-id"
	if _, err := Mark(tk, 1, noID); err == nil || err.Error() != "mark: not a request ID" {
		t.Errorf("bad ID: %v", err)
	}
	if VerifyMark(tk, m0, noID) {
		t.Error("mark verifies for a bad ID")
	}
}
