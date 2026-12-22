package main

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

func TestExecutableProvenance(t *testing.T) {
	revision := strings.Repeat("a", 40)
	info := func(rev, modified string) *debug.BuildInfo {
		return &debug.BuildInfo{Path: probePackage, Main: debug.Module{Path: probeModule}, Settings: []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: modified}}}
	}
	missing := &debug.BuildInfo{Path: probePackage, Main: debug.Module{Path: probeModule}}
	for _, tt := range []struct {
		name         string
		build        *debug.BuildInfo
		checkout     string
		dirty, goRun bool
		want         string
	}{
		{"matching stamped binary", info(revision, "false"), revision, false, false, "embedded_vcs"},
		{"mismatched binary", info(strings.Repeat("b", 40), "false"), revision, false, false, ""},
		{"dirty compiled binary", info(revision, "true"), revision, false, false, ""},
		{"missing compiled vcs", missing, revision, false, false, ""},
		{"missing build info", nil, revision, false, false, ""},
		{"dirty checkout", info(revision, "false"), revision, true, false, ""},
		{"missing checkout revision", info(revision, "false"), "", false, false, ""},
		{"malformed checkout revision", info(revision, "false"), "abcd", false, false, ""},
		{"verified go run fallback", missing, revision, false, true, "verified_go_run_checkout"},
		{"dirty go run", missing, revision, true, true, ""},
		{"fallback cannot override mismatch", info(strings.Repeat("b", 40), "false"), revision, false, true, ""},
		{"fallback cannot override dirty stamp", info(revision, "true"), revision, false, true, ""},
		{"fallback cannot override partial stamp", info(revision, ""), revision, false, true, ""},
		{"wrong main package", &debug.BuildInfo{Path: "command-line-arguments", Main: debug.Module{Path: probeModule}}, revision, false, true, ""},
		{"wrong module", &debug.BuildInfo{Path: probePackage, Main: debug.Module{Path: "other"}}, revision, false, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, e := verifyExecutable(tt.build, tt.checkout, tt.dirty, tt.goRun)
			if tt.want == "" {
				if e == nil {
					t.Fatal("unverifiable executable accepted")
				}
				return
			}
			if e != nil || p.Mode != tt.want {
				t.Fatalf("mode=%q error=%v", p.Mode, e)
			}
			if tt.goRun && p.BinaryRevision != "" {
				t.Fatal("fabricated embedded revision")
			}
		})
	}
}

func TestPlainGoRunFallback(t *testing.T) {
	for _, tt := range []struct {
		name, parent, cwd, command, executable, env string
		want                                        bool
	}{
		{"plain", "/repo/cmd/haiku-probe", "/repo/cmd/haiku-probe", "go\x00run\x00.\x00-manifest\x00private\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n\n", true},
		{"workspace off", "/repo/cmd/haiku-probe", "/repo/cmd/haiku-probe", "go\x00run\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\noff\n", true},
		{"different cwd", "/other", "/repo/cmd/haiku-probe", "go\x00run\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n\n", false},
		{"test launcher", "/repo", "/repo", "go\x00test\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n\n", false},
		{"file arguments", "/repo", "/repo", "go\x00run\x00main.go\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n\n", false},
		{"build overlay flag", "/repo", "/repo", "go\x00run\x00-overlay=overlay.json\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n\n", false},
		{"custom exec", "/repo", "/repo", "go\x00run\x00-exec=wrapper\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n\n", false},
		{"renamed compiled binary", "/repo", "/repo", "go\x00run\x00.\x00", "/tmp/haiku-probe", "\n\n", false},
		{"wrong executable", "/repo", "/repo", "go\x00run\x00.\x00", "/tmp/go-build123/b001/exe/other", "\n\n", false},
		{"GOFLAGS overlay", "/repo", "/repo", "go\x00run\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "-overlay=x\n\n", false},
		{"workspace", "/repo", "/repo", "go\x00run\x00.\x00", "/tmp/go-build123/b001/exe/haiku-probe", "\n/private/go.work\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if plainGoRun(tt.parent, tt.cwd, []byte(tt.command), tt.executable, tt.env) != tt.want {
				t.Fatal("incorrect go-run attribution")
			}
		})
	}
	// This test binary is not a plain `go run .` child, whatever its filename.
	if verifiedGoRunParent() {
		t.Fatal("test process accepted as go-run launcher")
	}
}

func TestRunProvenanceBeforeCredentialOrInput(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "credential-read")
	if e := os.WriteFile(filepath.Join(dir, "kv"), []byte("#!/bin/sh\nprintf called > \"$HAIKU_TEST_KV_MARKER\"\nexit 1\n"), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("HAIKU_TEST_KV_MARKER", marker)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, err := range []error{
		run(filepath.Join(dir, "missing-manifest.json"), filepath.Join(dir, "evidence"), time.Minute),
		runPhotos(filepath.Join(dir, "missing-photos.json"), filepath.Join(dir, "evidence"), time.Minute),
	} {
		if err == nil || (!strings.HasPrefix(err.Error(), "executable_") && !strings.HasPrefix(err.Error(), "checkout_provenance_")) {
			t.Fatalf("provenance was not first: %v", err)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("credential command executed before gate")
	}
	if _, err := os.Stat(filepath.Join(dir, "evidence")); !os.IsNotExist(err) {
		t.Fatal("created evidence before gate")
	}
}
