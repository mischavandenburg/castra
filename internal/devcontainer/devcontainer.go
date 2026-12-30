// Package devcontainer runs Microsoft's devcontainer CLI, which does all of
// the devcontainer.json work: builds, features, lifecycle commands, mounts.
package devcontainer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mischavandenburg/castra/internal/workspace"
)

// MinCLIVersion is the oldest devcontainer CLI castra has been verified with
// end to end. Newer releases are accepted, so `mise up` keeps working.
const MinCLIVersion = "0.89.0"

// InstallHint says how to get the CLI. castra never installs it itself.
const InstallHint = `  install it with mise:  mise use -g node@lts npm:@devcontainers/cli
  or with npm:           npm install -g @devcontainers/cli`

// CLI is a devcontainer CLI castra has found, run, and version-checked.
type CLI struct {
	Path    string
	Version string
}

// FindCLI locates the devcontainer CLI ($CASTRA_DEVCONTAINER, then PATH),
// runs it, and checks its version. Every error says how to fix it.
func FindCLI(ctx context.Context) (CLI, error) {
	path := os.Getenv("CASTRA_DEVCONTAINER")
	if path == "" {
		p, err := exec.LookPath("devcontainer")
		if err != nil {
			return CLI{}, fmt.Errorf("the devcontainer CLI is not on your PATH; castra needs it to build containers\n%s", InstallHint)
		}
		path = p
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(string(out))
		}
		if detail != "" {
			detail = ":\n  " + strings.ReplaceAll(detail, "\n", "\n  ")
		}
		return CLI{Path: path}, fmt.Errorf("the devcontainer CLI at %s does not run (%v)%s\n%s", path, err, detail, InstallHint)
	}

	version := lastLine(string(out))
	got, ok := parseVersion(version)
	if !ok {
		return CLI{Path: path}, fmt.Errorf("the devcontainer CLI at %s printed %q for --version, which is not a version", path, version)
	}
	want, _ := parseVersion(MinCLIVersion)
	if older(got, want) {
		return CLI{Path: path, Version: version}, fmt.Errorf(
			"the devcontainer CLI at %s is version %s; castra needs %s or newer\n  upgrade it with mise:  mise up npm:@devcontainers/cli\n  or with npm:           npm install -g @devcontainers/cli",
			path, version, MinCLIVersion)
	}
	return CLI{Path: path, Version: version}, nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// parseVersion reads "1.2.3", "v1.2.3" or "1.2.3-beta.1" as three numbers.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+ "); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func older(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// UpOptions describes one `devcontainer up` run.
type UpOptions struct {
	CLI        string
	EnginePath string
	Folder     string
	Name       string
	Recreate   bool
	Stderr     io.Writer
	// HangGrace is how long castra waits for the CLI to exit after it has
	// printed its result.
	HangGrace time.Duration
	// Running reports whether the workspace's container is running. Set, it
	// makes Up watch for a CLI that missed the container's start event and
	// waits for it forever (devcontainers/cli issue 1236, seen on Podman).
	Running func(context.Context) bool
	// StallGrace is how long the container may run while the CLI still waits
	// for its start event, which normally takes well under a second.
	StallGrace time.Duration
}

// Args is the argv castra passes to `devcontainer`. Dotfiles flags are never
// among them: the CLI installs dotfiles without the forwarded agent, which
// fails on a private repo, so castra installs them itself over SSH.
func (o UpOptions) Args() []string {
	args := []string{
		"up",
		"--docker-path", o.EnginePath,
		"--workspace-folder", o.Folder,
		"--id-label", workspace.Label + "=" + o.Name,
		"--log-format", "text",
		// The resolved remoteEnv comes back in the result, for castra's sessions.
		"--include-merged-configuration",
	}
	// The devcontainer markers castra's sessions get, for the lifecycle
	// commands too (DevPod sets them on the container itself).
	for _, kv := range workspace.MarkerEnv(o.Name) {
		args = append(args, "--remote-env", kv)
	}
	if o.Recreate {
		args = append(args, "--remove-existing-container")
	}
	return args
}

// Result is what `devcontainer up` prints on success.
type Result struct {
	Outcome               string `json:"outcome"`
	Message               string `json:"message"`
	Description           string `json:"description"`
	ContainerID           string `json:"containerId"`
	RemoteUser            string `json:"remoteUser"`
	RemoteWorkspaceFolder string `json:"remoteWorkspaceFolder"`
	MergedConfiguration   struct {
		// RemoteEnv is devcontainer.json's remoteEnv with ${containerEnv:...}
		// already resolved; a null value means unset the variable.
		RemoteEnv map[string]*string `json:"remoteEnv"`
	} `json:"mergedConfiguration"`
}

// errStalled is a CLI that waits for the start event of a container that has
// long been running.
var errStalled = errors.New("the devcontainer CLI got stuck waiting for the container to start, although it runs (devcontainers/cli issue 1236); try again")

// Up runs `devcontainer up` and returns its result. Build output streams to
// opts.Stderr as it happens. A CLI that stalls on a missed start event is
// ended and run once more: it then finds the container running, needs no start
// event, and does the lifecycle commands, none of which the first run reached.
func Up(ctx context.Context, opts UpOptions) (Result, error) {
	res, err := run(ctx, opts)
	if !errors.Is(err, errStalled) {
		return res, err
	}
	if ctx.Err() != nil { // Ctrl-C while the stuck CLI was being ended
		return Result{}, ctx.Err()
	}
	if opts.Stderr != nil {
		fmt.Fprintln(opts.Stderr, "castra: the container runs, but the devcontainer CLI got stuck waiting for it (devcontainers/cli issue 1236); running the CLI again to finish")
	}
	opts.Recreate = false
	return run(ctx, opts)
}

// run is one run of `devcontainer up`.
func run(ctx context.Context, opts UpOptions) (Result, error) {
	grace := opts.HangGrace
	if grace == 0 {
		grace = 30 * time.Second
	}
	cmd := exec.Command(opts.CLI, opts.Args()...)
	cmd.Stderr = opts.Stderr
	// Its own process group, so stopping it stops the engine commands it
	// started too, and a Ctrl-C on the terminal reaches castra alone, which
	// then ends the group in order.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start devcontainer CLI: %w", err)
	}

	// results carries the one result line, then closes when stdout ends. It
	// is read to the end before cmd.Wait runs: Wait closes the pipe, and
	// calling it early can drop the result line of a CLI that exits fast
	// (seen in CI, about 1 run in 300 under load).
	results := make(chan Result, 1)
	go func() {
		defer close(results)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		found := false
		for sc.Scan() {
			var r Result
			line := strings.TrimSpace(sc.Text())
			if !found && strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &r) == nil && r.Outcome != "" {
				results <- r
				found = true
				continue
			}
			if opts.Stderr != nil && line != "" {
				fmt.Fprintln(opts.Stderr, line)
			}
		}
	}()

	watchCtx, stopWatching := context.WithCancel(ctx)
	defer stopWatching()

	var res Result
	var ok bool
	select {
	case res, ok = <-results:
	case <-stalled(watchCtx, cmd.Process.Pid, opts):
		terminate(cmd, results)
		return Result{}, errStalled
	case <-ctx.Done():
		terminate(cmd, results)
		return Result{}, ctx.Err()
	}
	if !ok { // stdout ended without a result
		return Result{}, fmt.Errorf("devcontainer up printed no result: %v", cmd.Wait())
	}

	// The result is in. Give the CLI time to exit (stdout closes when it does),
	// then stop waiting.
	select {
	case <-results:
		if err := cmd.Wait(); err != nil && res.Outcome == "success" && opts.Stderr != nil {
			fmt.Fprintf(opts.Stderr, "castra: the devcontainer CLI reported success but then exited with %v; continuing\n", err)
		}
	case <-time.After(grace):
		terminate(cmd, results)
		if opts.Stderr != nil {
			fmt.Fprintf(opts.Stderr, "castra: the devcontainer CLI printed its result but did not exit within %s; continuing\n", grace)
		}
	case <-ctx.Done():
		terminate(cmd, results)
		return Result{}, ctx.Err()
	}
	if res.Outcome != "success" {
		return res, fmt.Errorf("devcontainer up failed: %s %s", res.Message, res.Description)
	}
	if res.ContainerID == "" || res.RemoteUser == "" {
		return res, fmt.Errorf("devcontainer up result lacks containerId or remoteUser")
	}
	return res, nil
}

// stalled returns a channel that closes once the CLI, the leader of process
// group pgid, has waited opts.StallGrace for the start event of a container
// that is running. Silence alone proves nothing, because a build or a
// postCreateCommand can be quiet for many minutes. The wait itself is visible:
// see waitsForStart.
func stalled(ctx context.Context, pgid int, opts UpOptions) <-chan struct{} {
	found := make(chan struct{})
	if opts.Running == nil {
		return found
	}
	grace := opts.StallGrace
	if grace == 0 {
		grace = 10 * time.Second
	}
	go func() {
		tick := time.NewTicker(grace / 5)
		defer tick.Stop()
		var since time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			// waitsForStart comes last too: the event may arrive while the
			// engine is asked, and the CLI may then not be stopped any more.
			if !waitsForStart(ctx, pgid) || !opts.Running(ctx) || !waitsForStart(ctx, pgid) {
				since = time.Time{}
				continue
			}
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= grace {
				close(found)
				return
			}
		}
	}()
	return found
}

// waitsForStart reports whether the CLI, the leader of process group pgid, has
// its `podman events --format json --filter event=start` running. The CLI
// starts it right before the container and kills it when the start event
// arrives, before the first lifecycle command. So while it lives, no lifecycle
// command has begun, and ending the CLI loses nothing.
//
// Two things look like that wait and are not. The CLI's `podman run` stays
// attached and carries the user's own commands in its arguments, so the whole
// tail is compared. And the CLI kills only the process it started: when podman
// is a script that runs the real one, the real one lives on in the group, cut
// off from the CLI. So the wait has to descend from the CLI. When ps cannot
// tell, the answer is no and castra keeps waiting.
func waitsForStart(ctx context.Context, pgid int) bool {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "pid=", "-o", "ppid=", "-o", "pgid=", "-o", "args=").Output()
	if err != nil {
		return false
	}
	leader := strconv.Itoa(pgid)
	parent := map[string]string{} // of every process in the group
	var waits []string            // those that look like the wait
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != leader {
			continue
		}
		parent[f[0]] = f[1]
		if strings.HasSuffix(strings.Join(f, " "), " events --format json --filter event=start") {
			waits = append(waits, f[0])
		}
	}
	for _, pid := range waits {
		for range parent { // no line of descent is longer than the group
			if pid == leader {
				return true
			}
			pid = parent[pid]
		}
	}
	return false
}

// terminate ends the CLI and everything it started: SIGTERM to the process
// group, five seconds for it to exit, then SIGKILL. It reaps the process and
// drains stdout, which ends the reader.
func terminate(cmd *exec.Cmd, results <-chan Result) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	waited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-waited
	}
	for range results {
	}
}
