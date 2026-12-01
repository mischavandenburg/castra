package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mischavandenburg/castra/internal/sshconfig"
	"github.com/mischavandenburg/castra/internal/workspace"
)

// hostSetup gives a test its own home and state folder, and returns castra's
// SSH paths there and the path of this test binary, which is "this castra".
// It acts as a castra that can serve, as a release build does on any host: a
// test build on macOS carries no Linux servers and so moves nothing at all
// (TestNoServerHere covers that).
func hostSetup(t *testing.T) (sshconfig.Paths, string) {
	t.Helper()
	withServers(t, map[string][]byte{"amd64": []byte("linux/amd64 castra"), "arm64": []byte("linux/arm64 castra")})
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	paths, err := sshconfig.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	self, err := selfPath()
	if err != nil {
		t.Fatal(err)
	}
	return paths, self
}

// workspaceOn saves a record for name and writes its Host block naming bin.
func workspaceOn(t *testing.T, paths sshconfig.Paths, name, bin string) {
	t.Helper()
	st := workspace.State{Name: name, RemoteUser: "dev"}
	if err := workspace.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := paths.WriteHost(st, bin); err != nil {
		t.Fatal(err)
	}
}

// aCastra creates an executable file standing in for another castra.
func aCastra(t *testing.T, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func names(t *testing.T, paths sshconfig.Paths, name string) string {
	t.Helper()
	bin, err := paths.ProxyBinary(name)
	if err != nil {
		t.Fatalf("ProxyBinary(%s): %v", name, err)
	}
	return bin
}

// within runs f and fails the test at once when f has not returned after d,
// so a wait on a lock fails the test instead of hanging it.
func within[T any](t *testing.T, d time.Duration, what string, f func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- f() }()
	select {
	case v := <-done:
		return v
	case <-time.After(d):
		t.Fatalf("%s did not return within %v: it waited for a workspace another run holds", what, d)
		panic("unreachable")
	}
}

// untouched records a block's bytes and sets its mtime far in the past, and
// returns a check that both are still the same.
func untouched(t *testing.T, path string) func() bool {
	t.Helper()
	long := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(path, long, long); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return func() bool {
		after, err := os.ReadFile(path)
		fi, serr := os.Stat(path)
		return err == nil && serr == nil && bytes.Equal(before, after) && fi.ModTime().Equal(long)
	}
}

// TestPreRunMovesOnlyWorkspacesWhoseCastraIsGone (issue #5 and its review):
// before up, ssh and delete, castra points at itself the Host block of each
// workspace whose castra is gone, and of no other. A block naming another
// castra that still exists keeps its bytes and mtime, so a test build moves
// nothing it was not used on; so does one naming this castra. A workspace
// another run holds is skipped without waiting. A record castra cannot read,
// or one that names another workspace, is reported and skipped without
// stopping the rest. A block with no record, and a link put in place of a
// block, are left alone.
func TestPreRunMovesOnlyWorkspacesWhoseCastraIsGone(t *testing.T) {
	paths, self := hostSetup(t)
	other := aCastra(t, "castra-dev")
	gone := filepath.Join(t.TempDir(), "castra-0.1.0", "castra")

	for _, name := range []string{"gone-a", "gone-b", "busy", "broken", "copy", "linked"} {
		workspaceOn(t, paths, name, gone)
	}
	workspaceOn(t, paths, "kept", other)
	workspaceOn(t, paths, "current", self)
	keptAlone := untouched(t, paths.HostFile("kept"))
	currentAlone := untouched(t, paths.HostFile("current"))

	// A block with no record.
	if err := paths.WriteHost(workspace.State{Name: "orphan", RemoteUser: "dev"}, gone); err != nil {
		t.Fatal(err)
	}
	orphanAlone := untouched(t, paths.HostFile("orphan"))
	// A record castra cannot read, and a record that names another workspace.
	state, err := workspace.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{"broken.json": "{not json", "copy.json": `{"name": "kept"}`} {
		if err := os.WriteFile(filepath.Join(state, "workspaces", file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	busyAlone := untouched(t, paths.HostFile("busy"))
	// A link put in place of a block, to a file that must not change.
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Rename(paths.HostFile("linked"), elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, paths.HostFile("linked")); err != nil {
		t.Fatal(err)
	}
	elsewhereAlone := untouched(t, elsewhere)

	held, err := workspace.Lock("busy")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	root := newRootCmd()
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetOut(&stderr)
	root.SetArgs([]string{"ssh", "nosuch"})
	if err := within(t, 5*time.Second, "castra ssh nosuch", root.Execute); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("castra ssh nosuch: %v, want its own not-found error after the pre-run", err)
	}

	for _, name := range []string{"gone-a", "gone-b"} {
		if got := names(t, paths, name); got != self {
			t.Errorf("%s still names %s, want this castra", name, got)
		}
	}
	for name, alone := range map[string]func() bool{
		"kept, whose castra exists": keptAlone, "current": currentAlone, "orphan, without a record": orphanAlone,
		"busy, held by another run": busyAlone, "the file a link points at": elsewhereAlone,
	} {
		if !alone() {
			t.Errorf("the block of %s changed", name)
		}
	}
	out := stderr.String()
	for _, want := range []string{`workspace "broken"`, `workspace "copy"`, `workspace "linked"`, "2 workspaces named a castra that is gone"} {
		if !strings.Contains(out, want) {
			t.Errorf("stderr lacks %q:\n%s", want, out)
		}
	}
	for _, quiet := range []string{"kept", "current", "orphan", "busy"} {
		if strings.Contains(out, `the SSH settings of workspace "`+quiet+`"`) {
			t.Errorf("stderr reports %s, which had no problem:\n%s", quiet, out)
		}
	}
}

// TestProxyAndReadOnlyCommandsMoveNothing: the proxy is whichever castra a
// block names, the old one after an upgrade, so it moves no workspace; and a
// command that does not touch castra's SSH files runs no pre-run.
func TestProxyAndReadOnlyCommandsMoveNothing(t *testing.T) {
	paths, _ := hostSetup(t)
	gone := filepath.Join(t.TempDir(), "castra-0.1.0", "castra")
	workspaceOn(t, paths, "ws", gone)
	for _, args := range [][]string{{"proxy", "nosuch"}, {"version"}} {
		root := newRootCmd()
		var out bytes.Buffer
		root.SetErr(&out)
		root.SetOut(&out)
		root.SetArgs(args)
		_ = root.Execute()
		if got := names(t, paths, "ws"); got != gone {
			t.Errorf("castra %s moved ws to %s", strings.Join(args, " "), got)
		}
	}
}

// TestNoServerHere: a castra moves no workspace when it could not serve one,
// that is a build without the Linux servers on a host that is not Linux.
func TestNoServerHere(t *testing.T) {
	withServers(t, nil)
	if !noServerHere("darwin") || noServerHere("linux") {
		t.Error("without servers: want no server on darwin and the self-copy on linux")
	}
	withServers(t, map[string][]byte{"amd64": []byte("a"), "arm64": []byte("b")})
	if noServerHere("darwin") || noServerHere("linux") {
		t.Error("with servers, every host can serve")
	}
}

// TestPointHere: the workspace castra ssh connects to follows the castra you
// run, whatever its block named, and reports a change only once; a workspace
// another run holds is left as it is, at once.
func TestPointHere(t *testing.T) {
	paths, self := hostSetup(t)
	other := aCastra(t, "castra-release")
	workspaceOn(t, paths, "ws", other)
	if moved, err := pointHere(paths, "ws", self); err != nil || !moved {
		t.Fatalf("pointHere(ws) = %v, %v; want it moved", moved, err)
	}
	if got := names(t, paths, "ws"); got != self {
		t.Errorf("ws names %s, want this castra", got)
	}
	if moved, err := pointHere(paths, "ws", self); err != nil || moved {
		t.Errorf("pointHere again = %v, %v; want nothing to do", moved, err)
	}

	workspaceOn(t, paths, "held", other)
	lk, err := workspace.Lock("held")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lk.Release() }()
	type result struct {
		moved bool
		err   error
	}
	r := within(t, 5*time.Second, "pointHere on a held workspace", func() result {
		moved, err := pointHere(paths, "held", self)
		return result{moved, err}
	})
	if r.err != nil || r.moved {
		t.Errorf("pointHere on a held workspace = %v, %v; want it left alone", r.moved, r.err)
	}
	if got := names(t, paths, "held"); got != other {
		t.Errorf("held now names %s", got)
	}
}

// TestABuildWithoutServersTakesOverNothingThatWorks: a build without the
// Linux servers, as `go install` makes, never takes over a workspace that
// works, since it might not serve its container. It rescues one whose castra
// is gone on Linux, where it can serve, and nowhere else.
func TestABuildWithoutServersTakesOverNothingThatWorks(t *testing.T) {
	paths, self := hostSetup(t)
	withServers(t, nil)
	other := aCastra(t, "castra-release")
	gone := filepath.Join(t.TempDir(), "castra-0.1.0", "castra")
	workspaceOn(t, paths, "works", other)
	workspaceOn(t, paths, "broken", gone)
	if moved, err := pointHere(paths, "works", self); err != nil || moved {
		t.Errorf("pointHere from a build without servers = %v, %v; want nothing moved", moved, err)
	}
	if got := names(t, paths, "works"); got != other {
		t.Errorf("works now names %s", got)
	}
	var log bytes.Buffer
	followGone(&log, "darwin")
	if got := names(t, paths, "broken"); got != gone {
		t.Errorf("a macOS build without servers moved broken to %s", got)
	}
	followGone(&log, "linux")
	if got := names(t, paths, "broken"); got != self {
		t.Errorf("a Linux build without servers left broken on its gone castra (%s)", got)
	}
}
