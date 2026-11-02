package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
)

const probeModule = "chekky.tools/clairic-probe"

type ExecutableProvenance struct {
	Mode             string `json:"mode"`
	BinaryRevision   string `json:"binary_revision,omitempty"`
	BinaryModified   string `json:"binary_modified,omitempty"`
	CheckoutRevision string `json:"checkout_revision"`
	CheckoutDirty    bool   `json:"checkout_dirty"`
}

func verifyExecutable(info *debug.BuildInfo, checkout string, dirty, verifiedGoRun bool) (ExecutableProvenance, error) {
	p := ExecutableProvenance{CheckoutRevision: checkout, CheckoutDirty: dirty}
	if info == nil || info.Path != probeModule || info.Main.Path != probeModule {
		return p, errors.New("executable_build_info_missing_or_wrong_module")
	}
	settings := map[string]string{}
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	p.BinaryRevision = settings["vcs.revision"]
	p.BinaryModified = settings["vcs.modified"]
	if dirty || !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(checkout) {
		return p, errors.New("checkout_provenance_missing_or_dirty")
	}
	if settings["vcs"] == "" && p.BinaryRevision == "" && p.BinaryModified == "" && verifiedGoRun {
		// Go 1.22 doesn't discover a worktree's .git file. This is explicitly a
		// checked go-run source attribution, never an invented embedded revision.
		p.Mode = "verified_go_run_checkout"
		return p, nil
	}
	if settings["vcs"] != "git" || p.BinaryRevision == "" || p.BinaryModified == "" {
		return p, errors.New("executable_VCS_metadata_missing")
	}
	if p.BinaryModified != "false" {
		return p, errors.New("executable_VCS_metadata_dirty_or_invalid")
	}
	if p.BinaryRevision != checkout {
		return p, errors.New("executable_revision_mismatches_checkout")
	}
	p.Mode = "embedded_vcs"
	return p, nil
}

func currentProvenance() (ExecutableProvenance, error) {
	revision, revErr := exec.Command("git", "rev-parse", "HEAD").Output()
	status, statusErr := exec.Command("git", "status", "--porcelain").Output()
	info, ok := debug.ReadBuildInfo()
	if !ok {
		info = nil
	}
	return verifyExecutable(info, strings.TrimSpace(string(revision)), revErr != nil || statusErr != nil || len(status) > 0, verifiedGoRunParent())
}

// Fallback only for an actual Linux Go launcher running exactly `go run .`
// from this same directory. Renaming a compiled binary to a go-build path or
// passing an application flag cannot enable it. No parent arguments are logged.
func verifiedGoRunParent() bool {
	parent := filepath.Join("/proc", strconv.Itoa(os.Getppid()))
	goPath, err := exec.LookPath("go")
	if err != nil {
		return false
	}
	goInfo, err := os.Stat(goPath)
	if err != nil {
		return false
	}
	parentInfo, err := os.Stat(filepath.Join(parent, "exe"))
	if err != nil || !os.SameFile(goInfo, parentInfo) {
		return false
	}
	parentCWD, err := os.Readlink(filepath.Join(parent, "cwd"))
	if err != nil {
		return false
	}
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil || cwd != parentCWD {
		return false
	}
	command, err := os.ReadFile(filepath.Join(parent, "cmdline"))
	if err != nil {
		return false
	}
	args := bytes.Split(command, []byte{0})
	if len(args) < 3 || string(args[1]) != "run" || string(args[2]) != "." {
		return false
	}
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	if filepath.Base(executable) != "clairic-probe" || filepath.Base(filepath.Dir(executable)) != "exe" {
		return false
	}
	buildRoot := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(executable))))
	if !regexp.MustCompile(`^go-build[0-9]+$`).MatchString(buildRoot) {
		return false
	}
	// An overlay, custom -exec launcher or workspace can change which sources run.
	// The supported fallback is the plain documented invocation without those.
	env, err := exec.Command(goPath, "env", "GOFLAGS", "GOWORK").Output()
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSuffix(string(env), "\n"), "\n")
	return len(lines) == 2 && lines[0] == "" && (lines[1] == "" || lines[1] == "off")
}
