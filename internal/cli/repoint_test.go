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

// TestPreRunPointsHostBlocksAtThisCastra (issue #5): after an upgrade the Host
// blocks still name the old castra; the first `castra ssh` points every one at
// the running castra, leaves a block that already names it alone (same bytes,
// same mtime), skips and reports a record it cannot read without stopping the
// others, and does not bring back a block for a workspace without a record.
func TestPreRunPointsHostBlocksAtThisCastra(t *testing.T) {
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
	old := filepath.Join(t.TempDir(), "castra-0.1.0", "castra")

	stale := workspace.State{Name: "stale", RemoteUser: "dev"}
	current := workspace.State{Name: "current", RemoteUser: "dev"}
	broken := workspace.State{Name: "broken", RemoteUser: "dev"}
	for _, s := range []workspace.State{stale, current, broken} {
		if err := workspace.Save(s); err != nil {
			t.Fatal(err)
		}
	}
	for s, bin := range map[workspace.State]string{stale: old, current: self, broken: old} {
		if err := paths.WriteHost(s, bin); err != nil {
			t.Fatal(err)
		}
	}
	// A block left behind with no record must stay as it is.
	orphan := workspace.State{Name: "orphan", RemoteUser: "dev"}
	if err := paths.WriteHost(orphan, old); err != nil {
		t.Fatal(err)
	}
	// A record castra cannot read.
	state, err := workspace.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "workspaces", "broken.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	long := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(paths.HostFile("current"), long, long); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.HostFile("current"))
	if err != nil {
		t.Fatal(err)
	}
	orphanBefore, err := os.ReadFile(paths.HostFile("orphan"))
	if err != nil {
		t.Fatal(err)
	}

	root := newRootCmd()
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetOut(&stderr)
	root.SetArgs([]string{"ssh", "nosuch"})
	if err := root.Execute(); !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("castra ssh nosuch: %v, want its own not-found error after the pre-run", err)
	}

	if ok, err := paths.PointsAt("stale", self); err != nil || !ok {
		t.Errorf("the stale block does not name this castra (%v, %v):\n%s", ok, err, readFile(t, paths.HostFile("stale")))
	}
	after, err := os.ReadFile(paths.HostFile("current"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the current block was rewritten:\n%s\nwas:\n%s", after, before)
	}
	if fi, err := os.Stat(paths.HostFile("current")); err != nil || !fi.ModTime().Equal(long) {
		t.Errorf("the current block was touched: %v, %v", fi.ModTime(), err)
	}
	if ok, err := paths.PointsAt("broken", old); err != nil || !ok {
		t.Errorf("the unreadable workspace's block changed (%v, %v)", ok, err)
	}
	if !strings.Contains(stderr.String(), "workspace broken") {
		t.Errorf("the unreadable record was not reported; stderr:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "stale") || strings.Contains(stderr.String(), "orphan") {
		t.Errorf("stderr names a workspace that had no problem:\n%s", stderr.String())
	}
	if got := readFile(t, paths.HostFile("orphan")); got != string(orphanBefore) {
		t.Errorf("the block without a record changed:\n%s", got)
	}
	if _, err := os.Stat(paths.HostFile("nosuch")); err == nil {
		t.Error("a Host block appeared for a workspace castra has no record of")
	}

	// castra version does not run the pre-run: only the commands that write castra's
	// SSH files or connect through them do.
	if err := paths.WriteHost(stale, old); err != nil {
		t.Fatal(err)
	}
	root = newRootCmd()
	root.SetErr(&stderr)
	root.SetOut(&stderr)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if ok, _ := paths.PointsAt("stale", old); !ok {
		t.Error("castra version rewrote a Host block")
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
