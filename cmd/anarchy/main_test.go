// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// The tests run run() as a normal user, also when started as root.
func TestMain(m *testing.M) {
	geteuid = func() int { return 1000 }
	os.Exit(m.Run())
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		code       int
		stdoutPart string
		stderrPart string
	}{
		{"no args", nil, exitUsage, "", "usage: anarchy"},
		{"unknown", []string{"nope"}, exitUsage, "", "unknown subcommand"},
		{"unknown not echoed", []string{"<x>"}, exitUsage, "", "subcommands: api, cancel, check, core, migrate, nomail, resume, tenant, version"},
		{"version", []string{"version"}, exitOK, "anarchy dev ", ""},
		{"version extra arg", []string{"version", "x"}, exitUsage, "", "usage: anarchy version"},
		{"api extra arg", []string{"api", "x"}, exitUsage, "", "usage: anarchy api"},
		{"api without credentials", []string{"api"}, 1, "", "sync.key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := run(tt.args, &out, &errb); code != tt.code {
				t.Fatalf("exit code %d, want %d", code, tt.code)
			}
			if !strings.Contains(out.String(), tt.stdoutPart) {
				t.Errorf("stdout %q lacks %q", out.String(), tt.stdoutPart)
			}
			if !strings.Contains(errb.String(), tt.stderrPart) {
				t.Errorf("stderr %q lacks %q", errb.String(), tt.stderrPart)
			}
			if strings.Contains(errb.String(), "<x>") {
				t.Errorf("stderr echoes input: %q", errb.String())
			}
		})
	}
}
