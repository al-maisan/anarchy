// SPDX-License-Identifier: AGPL-3.0-or-later

package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestFromBuildInfo(t *testing.T) {
	settings := func(kv ...string) *debug.BuildInfo {
		bi := &debug.BuildInfo{}
		for i := 0; i < len(kv); i += 2 {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
		}
		return bi
	}
	tests := []struct {
		name string
		bi   *debug.BuildInfo
		want Info
		str  string
	}{
		{"no build info", nil, Info{"v1", "unknown", true}, "v1 unknown (modified)"},
		{"no vcs info", settings("-trimpath", "true"), Info{"v1", "unknown", true}, "v1 unknown (modified)"},
		{"clean", settings("vcs.revision", "abc", "vcs.modified", "false"), Info{"v1", "abc", false}, "v1 abc"},
		{"modified", settings("vcs.revision", "abc", "vcs.modified", "true"), Info{"v1", "abc", true}, "v1 abc (modified)"},
		{"modified flag missing", settings("vcs.revision", "abc"), Info{"v1", "abc", true}, "v1 abc (modified)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fromBuildInfo("v1", tt.bi)
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			if got.String() != tt.str {
				t.Fatalf("String() = %q, want %q", got.String(), tt.str)
			}
		})
	}
}
