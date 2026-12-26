// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/mail"
)

// The "wait N minutes" of the "could not move" mail, the reschedule page
// and the design is the repeat filter's time (design 3.19).
func TestRepeatWaitText(t *testing.T) {
	want := fmt.Sprintf("wait %d minutes", int(repeatTTL/time.Minute))
	m, err := mail.MoveText("t", mail.Slot{Start: time.Unix(0, 0), Length: time.Hour, Zone: time.UTC}, mail.MoveFailed, "https://example.org/a")
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{"mail": m.Body}
	for _, f := range []string{"../../web/_/strings.js", "../../docs/design.md"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		texts[f] = string(b)
	}
	for k, s := range texts {
		if !strings.Contains(s, want) {
			t.Errorf("%s: no %q", k, want)
		}
	}
}
