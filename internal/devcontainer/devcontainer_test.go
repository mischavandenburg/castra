package devcontainer

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestArgsNeverCarryDotfilesFlags(t *testing.T) {
	for _, recreate := range []bool{false, true} {
		args := UpOptions{EnginePath: "/usr/bin/podman", Folder: "/src/demo", Name: "demo", Recreate: recreate}.Args()
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--dotfiles") {
			t.Fatalf("dotfiles flag in %q", joined)
		}
		for _, want := range []string{"up", "--docker-path /usr/bin/podman", "--workspace-folder /src/demo", "--id-label castra.workspace=demo"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("%q missing from %q", want, joined)
			}
		}
		if got := strings.Contains(joined, "--remove-existing-container"); got != recreate {
			t.Fatalf("recreate=%v but args are %q", recreate, joined)
		}
		for _, want := range []string{"--include-merged-configuration", "--remote-env REMOTE_CONTAINERS=true", "--remote-env CASTRA=true", "--remote-env CASTRA_WORKSPACE=demo"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("%q missing from %q", want, joined)
			}
		}
	}
}

func TestUpReturnsResolvedRemoteEnv(t *testing.T) {
	cli := fakeCLI(t, `echo '{"outcome":"success","containerId":"abc","remoteUser":"dev","remoteWorkspaceFolder":"/workspaces/demo","mergedConfiguration":{"remoteEnv":{"PATH":"/usr/bin:/opt/x","GONE":null}}}'`)
	res, err := Up(context.Background(), UpOptions{CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	env := res.MergedConfiguration.RemoteEnv
	if p := env["PATH"]; p == nil || *p != "/usr/bin:/opt/x" {
		t.Fatalf("PATH = %v", p)
	}
	if gone, ok := env["GONE"]; !ok || gone != nil {
		t.Fatalf("GONE should be present and null, got %v %v", gone, ok)
	}
}

// fakeCLI writes a script that stands in for the devcontainer CLI.
func fakeCLI(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "devcontainer")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

const upSucceeds = `echo '{"outcome":"success","containerId":"abc123","remoteUser":"dev","remoteWorkspaceFolder":"/workspaces/demo"}'`

// stallingCLI is a fake CLI whose body can call `podman`, a stand-in for the
// engine that never answers: `podman events --format json --filter
// event=start &` is the wait the real CLI gets stuck in, and $dir/pids holds
// the ids of these stand-ins. Every run adds its arguments to the file runs
// reads.
func stallingCLI(t *testing.T, body string) (cli string, runs func() []string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte("#!/bin/sh\necho $$ >> "+dir+"/pids\nexec >/dev/null 2>&1\nsleep 60\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	read := func(name string) []string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	t.Cleanup(func() {
		for _, pid := range read("pids") {
			n, err := strconv.Atoi(pid)
			if err != nil {
				continue
			}
			// A process that was just killed can still be listed for a moment.
			for end := time.Now().Add(5 * time.Second); syscall.Kill(n, 0) == nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Errorf("Up left process %d of the CLI running", n)
					_ = syscall.Kill(n, syscall.SIGKILL)
					break
				}
			}
		}
	})
	cli = fakeCLI(t, "dir="+dir+"\nPATH=$dir:$PATH\necho \"$*\" >> $dir/runs\n"+body)
	return cli, func() []string { return read("runs") }
}

func always(context.Context) bool { return true }

type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

// TestUpRecoversFromMissedStartEvent covers devcontainers/cli issue 1236 as
// users meet it: the container runs, but the CLI missed its start event and
// waits for it without ever printing a result. Up ends that run and starts
// the CLI again, now on the container that is there.
func TestUpRecoversFromMissedStartEvent(t *testing.T) {
	cli, runs := stallingCLI(t, `case "$*" in
*--remove-existing-container*) echo "Container started" >&2; podman events --format json --filter event=start & wait ;;
*) `+upSucceeds+` ;;
esac`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var log bytes.Buffer
	res, err := Up(ctx, UpOptions{
		CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Recreate: true, Stderr: &log,
		Running: always, StallGrace: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if res.ContainerID != "abc123" {
		t.Fatalf("result %+v", res)
	}
	if got := runs(); len(got) != 2 || strings.Contains(got[1], "--remove-existing-container") {
		t.Fatalf("want a second run that keeps the container, got runs %q", got)
	}
	if got := strings.Count(log.String(), "castra: "); got != 1 {
		t.Fatalf("want one line from castra, got %d in %q", got, log.String())
	}
}

// TestUpGivesUpOnASecondStall: castra runs the CLI again once, not forever.
func TestUpGivesUpOnASecondStall(t *testing.T) {
	cli, runs := stallingCLI(t, `podman events --format json --filter event=start & wait`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := Up(ctx, UpOptions{
		CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard,
		Running: always, StallGrace: 300 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "1236") {
		t.Fatalf("want an error that names the CLI's issue, got %v", err)
	}
	if got := runs(); len(got) != 2 {
		t.Fatalf("want 2 runs, got %q", got)
	}
}

// TestUpStopsOnCancelDuringAStall: Ctrl-C while the stuck CLI is being ended
// starts no second run.
func TestUpStopsOnCancelDuringAStall(t *testing.T) {
	cli, _ := stallingCLI(t, `trap 'echo ending >&2; sleep 0.5; exit 0' TERM
podman events --format json --filter event=start & while :; do sleep 0.1; done`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	again := false
	_, err := Up(ctx, UpOptions{
		CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo",
		Stderr: writerFunc(func(p []byte) {
			if bytes.Contains(p, []byte("ending")) {
				cancel()
			}
			if bytes.Contains(p, []byte("castra: ")) {
				again = true
			}
		}),
		Running: always, StallGrace: 300 * time.Millisecond,
	})
	if err != context.Canceled {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if again {
		t.Fatal("castra announced a second run after Ctrl-C")
	}
}

// TestUpLeavesABusyCLIAlone: silence is no sign of a stall. Each CLI here
// prints nothing for ten times the grace, and none may be stopped. All the
// while another terminal runs the very command the CLI waits with.
func TestUpLeavesABusyCLIAlone(t *testing.T) {
	other, _ := stallingCLI(t, `podman events --format json --filter event=start & wait`)
	elsewhere := exec.Command(other)
	elsewhere.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := elsewhere.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-elsewhere.Process.Pid, syscall.SIGKILL)
		_ = elsewhere.Wait()
	}()

	const quiet = "sleep 1; " + upSucceeds
	for _, c := range []struct {
		name, body string
		running    bool
	}{
		{"a quiet postCreateCommand", quiet, true},
		{"a build, the container not running yet", `podman events --format json --filter event=start & ` + quiet + `; kill $!`, false},
		{"a start event that comes late", `podman events --format json --filter event=start & sleep 0.1; kill $!; ` + quiet, true},
		// podman can be a script that runs the real one. The CLI kills the
		// script when the event arrives, and the real one lives on.
		{"a podman events that lost its parent", `(podman events --format json --filter event=start &); ` + quiet + `; kill $(cat $dir/pids)`, true},
		{"a podman events that kept its parent, which lost the CLI", `(sh -c 'podman events --format json --filter event=start; :' &); ` + quiet + `; kill $(cat $dir/pids)`, true},
		// The CLI stays attached to its `podman run`, whose arguments carry
		// the lifecycle commands, so they can read like the wait itself.
		{"a lifecycle command that watches events", `podman run -l 'devcontainer.metadata=[{"postCreateCommand":"podman events --format json --filter event=start"}]' image & ` + quiet + `; kill $!`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cli, runs := stallingCLI(t, c.body)
			res, err := Up(context.Background(), UpOptions{
				CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard,
				Running: func(context.Context) bool { return c.running }, StallGrace: 100 * time.Millisecond,
			})
			if err != nil || res.ContainerID != "abc123" {
				t.Fatalf("Up = %+v, %v", res, err)
			}
			if got := runs(); len(got) != 1 {
				t.Fatalf("a busy CLI was stopped and run again: %q", got)
			}
		})
	}
}

// TestUpSurvivesHangingCLI: the CLI prints its result and then never exits.
func TestUpSurvivesHangingCLI(t *testing.T) {
	cli := fakeCLI(t, `echo '{"outcome":"success","containerId":"abc123","remoteUser":"dev","remoteWorkspaceFolder":"/workspaces/demo"}'; exec sleep 60`)
	startedAt := time.Now()
	res, err := Up(context.Background(), UpOptions{CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard, HangGrace: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(startedAt); took > 5*time.Second {
		t.Fatalf("Up waited %s on a hanging CLI", took)
	}
	if res.ContainerID != "abc123" || res.RemoteUser != "dev" || res.RemoteWorkspaceFolder != "/workspaces/demo" {
		t.Fatalf("result %+v", res)
	}
}

func TestUpReportsCLIError(t *testing.T) {
	cli := fakeCLI(t, `echo '{"outcome":"error","message":"build failed","description":"no such image"}'; exit 1`)
	_, err := Up(context.Background(), UpOptions{CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "build failed") {
		t.Fatalf("want the CLI's error, got %v", err)
	}
}

func TestFindCLIMissing(t *testing.T) {
	t.Setenv("CASTRA_DEVCONTAINER", "")
	t.Setenv("PATH", t.TempDir())
	_, err := FindCLI(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not on your PATH") || !strings.Contains(err.Error(), "mise use -g node@lts npm:@devcontainers/cli") {
		t.Fatalf("missing CLI: %v", err)
	}
}

func TestFindCLIOnPath(t *testing.T) {
	dir := filepath.Dir(fakeCLI(t, `echo 0.90.0`))
	t.Setenv("CASTRA_DEVCONTAINER", "")
	t.Setenv("PATH", dir)
	cli, err := FindCLI(context.Background())
	if err != nil || cli.Version != "0.90.0" || cli.Path != filepath.Join(dir, "devcontainer") {
		t.Fatalf("FindCLI = %+v, %v", cli, err)
	}
}

func TestFindCLIChecks(t *testing.T) {
	cases := []struct {
		name, script string
		wantErr      string // empty: must succeed
	}{
		{"oldest verified release", `echo 0.89.0`, ""},
		{"newer release", `echo 1.4.2`, ""},
		{"v prefix and a log line", `echo "starting"; echo v0.91.0`, ""},
		{"too old", `echo 0.88.9`, "castra needs 0.89.0 or newer"},
		{"mise shim with no version set", `echo "mise ERROR No version is set for shim: devcontainer" >&2; exit 1`, "No version is set for shim"},
		{"broken node", `echo "node: not found" >&2; exit 127`, "does not run"},
		{"not a version", `echo "hello"`, "not a version"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CASTRA_DEVCONTAINER", fakeCLI(t, c.script))
			_, err := FindCLI(context.Background())
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Fatalf("want an error containing %q, got %v", c.wantErr, err)
			}
		})
	}
}

// TestUpIsCancelled: a cancelled context ends the CLI and its process group
// (a build in progress) and reports the cancellation, so Ctrl-C during a
// long build does not leave work running.
func TestUpIsCancelled(t *testing.T) {
	cli := fakeCLI(t, `sleep 60; echo '{"outcome":"success","containerId":"abc","remoteUser":"dev"}'`)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	startedAt := time.Now()
	_, err := Up(ctx, UpOptions{CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard})
	if err != context.Canceled {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if took := time.Since(startedAt); took > 8*time.Second {
		t.Fatalf("Up took %s to stop after the cancellation", took)
	}
}

func TestUpWithoutResultFails(t *testing.T) {
	cli := fakeCLI(t, `echo "not json"; exit 2`)
	if _, err := Up(context.Background(), UpOptions{CLI: cli, EnginePath: "podman", Folder: "/x", Name: "demo", Stderr: io.Discard}); err == nil {
		t.Fatal("Up succeeded although the CLI printed no result")
	}
}
