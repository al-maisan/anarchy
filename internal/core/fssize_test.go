// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/syncapi"
)

// The example state filesystem fits the caps of the code (issue #75):
// every file kind at its cap, rounded up to whole blocks, plus the
// directories, one temp copy and the filesystem's own overhead, stays
// below the 80 % disk and inode alerts (design 3.14); the bulky parts
// (incoming copies, the seen hashes, the unusable log) are at most 25 %
// of the space (design 3.12).
func TestExampleFilesystemFits(t *testing.T) {
	b, err := os.ReadFile("../../examples/systemd/var-lib-anarchy.mount")
	if err != nil {
		t.Fatal(err)
	}
	size := regexp.MustCompile(`truncate -s ([0-9]+)M `).FindSubmatch(b)
	inodes := regexp.MustCompile(`mkfs\.ext4 -N ([0-9]+) -m 0 `).FindSubmatch(b)
	if size == nil || inodes == nil {
		t.Fatal("the example no longer says how to make the image")
	}
	mb, _ := strconv.ParseInt(string(size[1]), 10, 64)
	n, _ := strconv.ParseInt(string(inodes[1]), 10, 64)
	const (
		block             = 4 << 10
		defaultStateQuota = 150 // config: core.state_quota
		tenants           = syncapi.MaxTenants
	)
	disk := func(count, max int64) int64 { return count * ((max + block - 1) / block * block) }
	// Every file kind on the state filesystem, at its cap.
	requests := disk(tenants*defaultStateQuota, maxRequestFile)
	junk := disk(maxIncoming, syncapi.MaxEntry) + disk(1, maxSeenFile) + disk(1, maxUnusableLog)
	small := disk(1, maxDayFile) + disk(2, block) + disk(1, MaxRunState) + disk(1, MaxClockState) + // intake-day.json; the sync counter and the lock; run.json; clock.json
		disk(1, MaxNoMailList) + disk(1, MaxAddrDay) + disk(1, maxMarker) // nomail.json; addr-day.json; the marker of a killed run
	tenantState := disk(tenants, MaxTenantState) + disk(tenants, maxHold) // tenants/<name>/core.json and hold.json
	dirs := disk(3+2*tenants, 16<<10)                                     // root, incoming/, tenants/; per tenant its dir and requests/
	temp := disk(1, maxSeenFile)                                          // one writeAtomic copy in flight, of the largest file
	// ext4's own share (journal, inode tables, bitmaps); measured 47 MB
	// on a 1536 MB image with 40,000 inodes.
	usable := mb<<20 - (64<<20 + n*256)
	if need := requests + junk + small + tenantState + dirs + temp; need > usable*8/10 {
		t.Errorf("space: %d MB needed, %d MB at the 80 %% alert", need>>20, usable*8/10>>20)
	}
	if need := int64(tenants*defaultStateQuota+maxIncoming) + 3 + 8 + 2*tenants + 2*tenants + 1; need > n*8/10 {
		t.Errorf("inodes: %d needed, %d at the 80 %% alert", need, n*8/10)
	}
	if junk > mb<<20/4 {
		t.Errorf("bulky parts %d MB, more than 25 %% of %d MB", junk>>20, mb)
	}
}

// The sums above are complete: every place in core that writes a file is
// one of the counted kinds, so a new kind fails here until it is counted.
func TestEveryStateFileCounted(t *testing.T) {
	counted := []string{
		`writeAtomic(s.dir, r.ID+".json", b)`,            // requests: maxRequestFile
		`writeAtomic(in.dir, p.Hash+".json", p.Bytes)`,   // incoming: MaxEntry
		`writeAtomic(in.stateDir, "intake-day.json", b)`, // maxDayFile
		`writeAtomic(in.stateDir, "seen.json", b)`,       // maxSeenFile
		`writeAtomic(in.stateDir, "unusable.log", out)`,  // maxUnusableLog
		`os.OpenFile(path, os.O_RDWR|os.O_CREATE|`,       // the lock, empty
		`writeAtomic(dir, "core.json", b)`,               // tenants/<name>/core.json: MaxTenantState
		`writeAtomic(stateDir, "run.json", b)`,           // MaxRunState
		`writeAtomic(stateDir, "clock.json", b)`,         // MaxClockState
		`writeAtomic(stateDir, "nomail.json", b)`,        // MaxNoMailList
		`writeAtomic(stateDir, "addr-day.json", b)`,      // MaxAddrDay
		`writeAtomic(stateDir, markerFile, `,             // the marker: maxMarker
		`writeAtomic(dir, holdFile, data)`,               // tenants/<name>/hold.json: maxHold
		`writeAtomic(m.dir, m.name, m.new)`,              // migrate: replaces a request file, capped like it
		`writeAtomic(d, m.name, m.old)`,                  // migrate's copies: outside the state filesystem (copyTo)
		`os.Mkdir(copyTo, 0o700)`,                        // and their directories
		`os.MkdirAll(d, 0o700)`,
		`writeAtomic(dir, name string`,          // writeAtomic itself
		`os.CreateTemp(dir, "."+name+".tmp-*")`, // its temp copy
		`os.OpenFile(path, os.O_RDONLY|`,        // readCapped
		`os.MkdirAll(dir, 0o700)`,               // incoming/, tenants/<name>/requests/: counted in dirs
	}
	re := regexp.MustCompile(`writeAtomic\([^\n]*|os\.(?:OpenFile|WriteFile|Create|CreateTemp|Mkdir|MkdirAll)\([^\n]*`)
	files, _ := filepath.Glob("*.go")
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, call := range re.FindAllString(string(b), -1) {
			seen++
			ok := false
			for _, c := range counted {
				ok = ok || strings.HasPrefix(call, c)
			}
			if !ok {
				t.Errorf("%s: %s is not counted in TestExampleFilesystemFits", f, call)
			}
		}
	}
	if seen < len(counted) {
		t.Errorf("found %d writers, want at least %d (did the pattern break?)", seen, len(counted))
	}
}
