package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mischavandenburg/castra/internal/engine"
	"github.com/mischavandenburg/castra/internal/shell"
	"github.com/mischavandenburg/castra/internal/workspace"
)

// TestRefreshServerUsesTheRecordAfterTheLock: a connection that waits on the
// workspace's lock while `castra up` replaces the container carries on from
// the record up wrote. It does not ask the old container anything, does not
// save its stale copy over the new record, and hands back the new container
// to connect to.
func TestRefreshServerUsesTheRecordAfterTheLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	builds := map[string][]byte{"amd64": []byte("linux/amd64 castra"), "arm64": []byte("linux/arm64 castra")}
	withServers(t, builds)

	// An engine that logs every call and answers like an amd64 container
	// without a server, so a probe and an install would both succeed.
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "podman")
	script := "#!/bin/sh\necho \"$*\" >> " + shell.Quote(calls) + "\nprintf '/home/dev\\nx86_64\\n\\nno\\n'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	eng := engine.Engine{Name: "podman", Path: fake}

	before := workspace.State{Name: "demo", Engine: "podman", ContainerID: "old", RemoteUser: "dev", RemoteHome: "/home/dev", ServerSum: "from-another-build"}
	if err := workspace.Save(before); err != nil {
		t.Fatal(err)
	}
	held, err := workspace.Lock("demo")
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		st  workspace.State
		err error
	}
	done := make(chan result, 1)
	go func() {
		st, err := refreshServer(context.Background(), eng, before, io.Discard)
		done <- result{st, err}
	}()
	// While the connection waits, up replaces the container and installs
	// the server.
	after := before
	after.ContainerID = "new"
	after.ServerSum = sumOf(builds["amd64"])
	if err := workspace.Save(after); err != nil {
		t.Fatal(err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("refreshServer: %v", r.err)
	}
	if r.st.ContainerID != "new" {
		t.Errorf("refreshServer handed back container %q, want the new one", r.st.ContainerID)
	}
	saved, err := workspace.Load("demo")
	if err != nil {
		t.Fatal(err)
	}
	if saved != after {
		t.Errorf("the record is now %+v, want the one up wrote, %+v", saved, after)
	}
	if b, err := os.ReadFile(calls); err == nil {
		t.Errorf("the engine was asked something:\n%s", b)
	}
}

// TestProxyExecsIntoTheContainerTheRecordNamesAfterTheLock: the proxy, which
// waited on the lock while `castra up` replaced the container, execs into the
// new container, not the one it read about before the wait.
func TestProxyExecsIntoTheContainerTheRecordNamesAfterTheLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	builds := map[string][]byte{"amd64": []byte("linux/amd64 castra"), "arm64": []byte("linux/arm64 castra")}
	withServers(t, builds)
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *inspect*) echo true ;; *) printf '/home/dev\\nx86_64\\n\\nno\\n' ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	before := workspace.State{Name: "demo", Engine: "podman", ContainerID: "old", RemoteUser: "dev", RemoteHome: "/home/dev", Workdir: "/workspaces/demo", ServerSum: "from-another-build"}
	if err := workspace.Save(before); err != nil {
		t.Fatal(err)
	}
	held, err := workspace.Lock("demo")
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		argv []string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		argv, err := proxyArgv(context.Background(), "demo", io.Discard)
		done <- result{argv, err}
	}()
	after := before
	after.ContainerID = "new"
	after.ServerSum = sumOf(builds["amd64"])
	if err := workspace.Save(after); err != nil {
		t.Fatal(err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("proxyArgv: %v", r.err)
	}
	if got := strings.Join(r.argv, " "); !strings.Contains(got, " new ") || strings.Contains(got, " old ") {
		t.Errorf("the proxy would exec %q, want the new container", got)
	}
}
