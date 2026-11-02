package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestExecutableProvenance(t *testing.T) {
	revision := strings.Repeat("a", 40)
	info := func(rev, modified string) *debug.BuildInfo {
		return &debug.BuildInfo{Path: probeModule, Main: debug.Module{Path: probeModule}, Settings: []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: modified}}}
	}
	missing := &debug.BuildInfo{Path: probeModule, Main: debug.Module{Path: probeModule}}
	for _, test := range []struct {
		name         string
		build        *debug.BuildInfo
		dirty, goRun bool
		wantMode     string
	}{
		{"matching stamped binary", info(revision, "false"), false, false, "embedded_vcs"},
		{"mismatched binary", info(strings.Repeat("b", 40), "false"), false, false, ""},
		{"dirty compiled binary in clean cwd", info(revision, "true"), false, false, ""},
		{"missing VCS compiled binary", missing, false, false, ""},
		{"absent build info", nil, false, false, ""},
		{"dirty checkout", info(revision, "false"), true, false, ""},
		{"verified plain go run fallback", missing, false, true, "verified_go_run_checkout"},
		{"dirty go run", missing, true, true, ""},
		{"go run cannot override mismatched VCS", info(strings.Repeat("b", 40), "false"), false, true, ""},
		{"go run cannot override dirty VCS", info(revision, "true"), false, true, ""},
		{"go run cannot override partial VCS", info(revision, ""), false, true, ""},
		{"wrong main package", &debug.BuildInfo{Path: "command-line-arguments", Main: debug.Module{Path: probeModule}}, false, true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, err := verifyExecutable(test.build, revision, test.dirty, test.goRun)
			if test.wantMode == "" {
				if err == nil {
					t.Fatal("unverifiable executable accepted")
				}
				return
			}
			if err != nil || p.Mode != test.wantMode {
				t.Fatalf("mode=%q err=%v", p.Mode, err)
			}
			if test.goRun && p.BinaryRevision != "" {
				t.Fatal("fabricated embedded commit for fallback")
			}
		})
	}
}
