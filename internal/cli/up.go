package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/mischavandenburg/castra/internal/config"
	"github.com/mischavandenburg/castra/internal/devcontainer"
	"github.com/mischavandenburg/castra/internal/engine"
	"github.com/mischavandenburg/castra/internal/lock"
	"github.com/mischavandenburg/castra/internal/servers"
	"github.com/mischavandenburg/castra/internal/sshconfig"
	"github.com/mischavandenburg/castra/internal/workspace"
)

type upFlags struct {
	name            string
	engine          string
	recreate        bool
	dotfiles        string
	dotfilesRefresh bool
}

func newUpCmd() *cobra.Command {
	var f upFlags
	cmd := &cobra.Command{
		Use:   "up [folder | workspace]",
		Short: "Build and start the devcontainer for a folder (castra ponere: pitch camp)",
		Long: `Build and start the devcontainer for a folder, using its .devcontainer configuration.
The argument is a folder (default: the current one) or the name of a workspace castra already knows.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := "."
			if len(args) == 1 {
				target = args[0]
			}
			_, err := up(cmd.Context(), target, f, cmd.ErrOrStderr())
			return err
		},
	}
	cmd.Flags().StringVar(&f.name, "name", "", "workspace name (default: the folder's name)")
	cmd.Flags().StringVar(&f.engine, "engine", "", "container engine: podman or docker (default: podman if installed)")
	cmd.Flags().BoolVar(&f.recreate, "recreate", false, "remove the container and build a new one")
	cmd.Flags().StringVar(&f.dotfiles, "dotfiles", "", "dotfiles repository to clone into ~/dotfiles (overrides the config file)")
	cmd.Flags().BoolVar(&f.dotfilesRefresh, "dotfiles-refresh", false, "pull and reinstall dotfiles even if ~/dotfiles exists")
	return cmd
}

// resolveTarget turns the `up` argument into a folder and a workspace name.
func resolveTarget(target, name string) (string, string, error) {
	if fi, err := os.Stat(target); err == nil && fi.IsDir() {
		folder, err := filepath.Abs(target)
		if err != nil {
			return "", "", err
		}
		if name == "" {
			if name, err = workspace.NameFromFolder(folder); err != nil {
				return "", "", err
			}
		} else if name, err = workspace.CleanName(name); err != nil {
			return "", "", err
		}
		return folder, name, nil
	}
	st, err := workspace.Load(target)
	if err != nil {
		return "", "", fmt.Errorf("%q is neither a folder nor a known workspace", target)
	}
	return st.Folder, st.Name, nil
}

func up(ctx context.Context, target string, f upFlags, log io.Writer) (workspace.State, error) {
	// Refuse before anything else, and long before a build that can take
	// minutes, when this castra has nothing it could put in a Linux container.
	if noServerHere(runtime.GOOS) {
		return workspace.State{}, noServersErr(runtime.GOOS)
	}
	folder, name, err := resolveTarget(target, f.name)
	if err != nil {
		return workspace.State{}, err
	}
	held, err := workspace.Lock(name)
	if err != nil {
		return workspace.State{}, err
	}
	defer func() { _ = held.Release() }()

	cfg, err := config.Load()
	if err != nil {
		return workspace.State{}, err
	}
	// An existing workspace stays on the engine it was created with; moving
	// it would leave its container behind on the old engine.
	prev, prevErr := workspace.Load(name)
	if prevErr == nil && f.engine != "" && f.engine != prev.Engine {
		return workspace.State{}, fmt.Errorf("workspace %s runs on %s; to move it to %s, `castra delete %s` first", name, prev.Engine, f.engine, name)
	}
	eng, err := engine.Detect(firstNonEmpty(f.engine, prev.Engine, cfg.Engine))
	if err != nil {
		return workspace.State{}, err
	}
	cli, err := devcontainer.FindCLI(ctx)
	if err != nil {
		return workspace.State{}, err
	}
	paths, err := sshconfig.DefaultPaths()
	if err != nil {
		return workspace.State{}, err
	}
	self, err := selfPath()
	if err != nil {
		return workspace.State{}, err
	}

	fmt.Fprintf(log, "castra: pitching camp for %s from %s with %s\n", name, folder, eng.Name)
	// Ctrl-C, SIGTERM or a closed terminal while the devcontainer CLI builds
	// cancels this context, and Up then ends the CLI's whole process group
	// (it is in its own group, so the signal alone would not reach it).
	// Everywhere else castra dies on the signal the ordinary way.
	buildCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	opts := devcontainer.UpOptions{
		CLI: cli.Path, EnginePath: eng.Path, Folder: folder, Name: name, Recreate: f.recreate, Stderr: log,
	}
	if eng.Name == "podman" { // the stall it watches for has not been seen on Docker
		opts.Running = func(ctx context.Context) bool {
			states, _ := eng.States(ctx, workspace.Label+"="+name)
			return slices.Contains(slices.Collect(maps.Values(states)), "running")
		}
	}
	res, err := devcontainer.Up(buildCtx, opts)
	stop()
	if err != nil {
		return workspace.State{}, err
	}

	st := workspace.State{
		Name: name, Folder: folder, Engine: eng.Name,
		ContainerID: res.ContainerID, RemoteUser: res.RemoteUser, Workdir: res.RemoteWorkspaceFolder,
	}
	fresh := prevErr != nil || prev.ContainerID != st.ContainerID
	facts, err := probe(ctx, eng, st)
	if err != nil {
		return st, err
	}
	st.RemoteHome = facts.home
	srv, err := serverFor(facts.arch)
	if err != nil {
		return st, err
	}
	if facts.serverSum != srv.sum {
		if err := installServer(ctx, eng, st, srv, log); err != nil {
			return st, err
		}
	}
	st.ServerSum = srv.sum
	if err := writeRemoteEnv(ctx, eng, st, res.MergedConfiguration.RemoteEnv); err != nil {
		return st, err
	}
	if err := workspace.Save(st); err != nil {
		return st, err
	}
	if err := paths.WriteHost(st, self); err != nil {
		return st, err
	}
	if changed, err := paths.EnsureInclude(); err != nil {
		return st, err
	} else if changed {
		fmt.Fprintf(log, "castra: added an Include for %s to %s\n", paths.Config, paths.UserConfig)
	}

	repo := firstNonEmpty(f.dotfiles, cfg.Dotfiles.Repo)
	switch {
	case repo == "":
		if fresh {
			cfgPath, _ := config.Path()
			fmt.Fprintf(log, "castra: no dotfiles configured; to install yours in every new container, add to %s:\n  dotfiles:\n    repo: git@github.com:you/dotfiles.git\n", cfgPath)
		}
	case facts.dotfiles && !f.dotfilesRefresh:
		// Already installed: nothing to clone, so no SSH session to open.
		fmt.Fprintf(log, "castra: dotfiles already in %s/%s, skipping\n", st.RemoteHome, remoteDotfiles)
	default:
		if err := installDotfiles(ctx, st, paths, repo, cfg.Dotfiles.Install, f.dotfilesRefresh, log); err != nil {
			return st, err
		}
	}
	fmt.Fprintf(log, "castra: %s is up. Connect with `castra ssh %s` or `ssh %s`\n", name, name, st.Alias())
	return st, nil
}

// binary is a castra build to put in a container as its server: the bytes
// and their sha256.
type binary struct {
	data []byte
	sum  string
}

func newBinary(data []byte) binary {
	sum := sha256.Sum256(data)
	return binary{data: data, sum: hex.EncodeToString(sum[:])}
}

// readSelf is this castra executable, as a server for a container.
func readSelf() (binary, error) {
	path, err := selfPath()
	if err != nil {
		return binary{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return binary{}, err
	}
	return newBinary(data), nil
}

// installRelease is the way out of every case a build without the Linux
// servers cannot handle.
const installRelease = "install a release build, as the README's Install section shows"

// serverFor is the castra build to put in a container of architecture arch,
// where it runs `castra server` for each session. A release build carries the
// Linux builds for amd64 and arm64 and takes the container's. A build without
// them, as `go install` makes, copies its own executable, which only works
// from a Linux host of the container's architecture. arch is the container's
// own answer, so error messages quote it rather than print it raw.
func serverFor(arch string) (binary, error) {
	if len(servers.Linux) > 0 {
		data, ok := servers.Linux[arch]
		if !ok {
			return binary{}, fmt.Errorf("the container is %q, and castra's server runs in %s containers",
				arch, strings.Join(slices.Sorted(maps.Keys(servers.Linux)), " and "))
		}
		if len(data) == 0 {
			return binary{}, fmt.Errorf("this castra's server for %s containers is empty: it was built with "+
				"-tags castra_embed but without the server builds, which scripts/release makes; %s", arch, installRelease)
		}
		return newBinary(data), nil
	}
	if err := copySelfErr(runtime.GOOS, runtime.GOARCH, arch); err != nil {
		return binary{}, err
	}
	return readSelf()
}

// copySelfErr says why a castra for goos/goarch without the Linux servers
// cannot put itself in a container of architecture arch, or nil when it can.
func copySelfErr(goos, goarch, arch string) error {
	switch {
	case goos != "linux":
		return noServersErr(goos)
	case arch != goarch:
		return fmt.Errorf("the container is %q and this castra is %s: built without the Linux servers, "+
			"as `go install` builds are, castra can only copy itself into containers of its own architecture; %s",
			arch, goarch, installRelease)
	}
	return nil
}

// noServersErr is the answer on a host that is not Linux when castra carries
// no Linux servers: its own executable cannot run in a Linux container.
func noServersErr(goos string) error {
	return fmt.Errorf("this castra carries no Linux server for the container: it was built without them, "+
		"as `go install` builds are, and a %s binary cannot run in a Linux container; %s", goos, installRelease)
}

// serverKnown reports whether sum names a server this castra would install,
// so a connection can skip asking the container which one it has. A release
// build knows its two Linux builds, any other build only itself.
func serverKnown(sum string) (bool, error) {
	if sum == "" {
		return false, nil
	}
	if len(servers.Linux) > 0 {
		for _, data := range servers.Linux {
			if newBinary(data).sum == sum {
				return true, nil
			}
		}
		return false, nil
	}
	self, err := readSelf()
	if err != nil {
		return false, err
	}
	return self.sum == sum, nil
}

// selfPath is where this castra executable lives, symlinks resolved, as the
// ProxyCommand names it.
func selfPath() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// migrate brings castra's SSH files from an older build to this layout.
func migrate() error {
	paths, err := sshconfig.DefaultPaths()
	if err != nil {
		return err
	}
	self, err := selfPath()
	if err != nil {
		return err
	}
	return paths.Migrate(workspace.All, self)
}

// noServerHere reports whether a castra for goos has nothing it could put in
// a Linux container: built without the Linux servers, as `go install` builds
// are, on a host that is not Linux.
func noServerHere(goos string) bool { return len(servers.Linux) == 0 && goos != "linux" }

// followGone points at this castra, the way `up` writes it, the Host block of
// every workspace whose ProxyCommand names a castra that no longer exists.
// mise keeps every castra version at its own path, so after an upgrade the
// blocks still name the old version: they keep working through it while it
// is installed, and once it is removed the next `castra ssh`, `castra up` or
// `castra delete` moves them here, so plain `ssh <name>.castra` works again.
// A workspace whose castra still exists is left alone, so a test build run
// from anywhere takes over nothing that works. A workspace whose castra is
// gone is broken already, so any castra that can serve on goos may take it;
// one that cannot moves nothing. A workspace another run holds is skipped,
// never waited for: that run writes or removes the block itself, and the
// next command looks again. One workspace's problem is reported and never
// stops the command.
func followGone(log io.Writer, goos string) {
	if noServerHere(goos) {
		return
	}
	paths, err := sshconfig.DefaultPaths()
	if err != nil {
		fmt.Fprintf(log, "castra: cannot find the SSH settings of your workspaces: %v\n", err)
		return
	}
	self, err := selfPath()
	if err != nil {
		fmt.Fprintf(log, "castra: cannot tell where this castra is: %v\n", err)
		return
	}
	names, err := workspace.Names()
	if err != nil {
		fmt.Fprintf(log, "castra: cannot list your workspaces: %v\n", err)
		return
	}
	gone := func(bin string, err error) bool { return err == nil && bin != self && !present(bin) }
	moved := 0
	for _, name := range names {
		if !gone(paths.ProxyBinary(name)) {
			continue
		}
		ok, err := pointAt(paths, name, self, gone)
		switch {
		case err != nil:
			fmt.Fprintf(log, "castra: cannot point the SSH settings of workspace %q at this castra: %v\n", name, err)
		case ok:
			moved++
		}
	}
	switch moved {
	case 0:
	case 1:
		fmt.Fprintf(log, "castra: 1 workspace named a castra that is gone; its SSH settings now name %s\n", self)
	default:
		fmt.Fprintf(log, "castra: %d workspaces named a castra that is gone; their SSH settings now name %s\n", moved, self)
	}
}

// pointHere points the workspace's Host block at this castra unless it names
// it already: the workspace you `castra ssh` into follows the castra you ran,
// as one you `castra up` does. It reports whether the block changed. Only a
// release build, which carries the server for every architecture, takes
// over a workspace this way: a build without the Linux servers could not
// serve a container of another architecture, and would break a workspace
// that works. `castra up`, which asks the container first, is how such a
// build takes one.
func pointHere(paths sshconfig.Paths, name, self string) (bool, error) {
	if len(servers.Linux) == 0 {
		return false, nil
	}
	return pointAt(paths, name, self, func(bin string, err error) bool { return err != nil || bin != self })
}

// pointAt rewrites the workspace's Host block to run self, the way `up`
// writes it, if stale still holds for the castra the block names once the
// workspace's lock is held and its record read again. A workspace another run
// holds, or one deleted meanwhile, is left alone. It reports whether it wrote.
func pointAt(paths sshconfig.Paths, name, self string, stale func(string, error) bool) (bool, error) {
	held, err := workspace.TryLock(name)
	if errors.Is(err, lock.ErrBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = held.Release() }()
	st, err := workspace.Load(name)
	if errors.Is(err, workspace.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !stale(paths.ProxyBinary(name)) {
		return false, nil
	}
	if err := paths.WriteHost(st, self); err != nil {
		return false, err
	}
	return true, nil
}

// present reports whether path is still a file castra could run. Only a path
// that does not exist counts as gone; any other error, such as a folder that
// may not be read, leaves the workspace as it is.
func present(path string) bool {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	return err != nil || fi.Mode().IsRegular()
}

// castra's files in the remote user's home. The probe passes these names to
// its script as arguments, so the layout lives here and nowhere else.
const (
	remoteBin      = ".castra/bin/castra"
	remoteEnvFile  = ".castra/remote-env.json"
	remoteDotfiles = "dotfiles"
)

func serverPath(st workspace.State) string    { return st.RemoteHome + "/" + remoteBin }
func remoteEnvPath(st workspace.State) string { return st.RemoteHome + "/" + remoteEnvFile }

// facts is what one probe of the container tells castra.
type facts struct {
	home      string // the remote user's home directory
	arch      string // GOARCH of the container
	serverSum string // sha256 of the installed server, or ""
	dotfiles  bool   // ~/dotfiles is a git checkout
}

// probe asks the container everything castra needs to know in one exec.
// Paths are relative to the home and arrive as arguments, never spliced in.
func probe(ctx context.Context, eng engine.Engine, st workspace.State) (facts, error) {
	const script = `h=$(awk -F: -v u="$(id -u)" '$3==u {print $6; exit}' /etc/passwd 2>/dev/null); h="${h:-$HOME}"
cd "$h" || exit 1
printf '%s\n' "$h"
uname -m
cat "$1.sha256" 2>/dev/null; echo
test -d "$2/.git" && echo yes || echo no`
	out, err := eng.Exec(ctx, st.RemoteUser, st.ContainerID, nil, "sh", "-c", script, "sh", remoteBin, remoteDotfiles)
	if err != nil {
		return facts{}, err
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != 4 || lines[0] == "" {
		return facts{}, fmt.Errorf("could not read the container's user, home and state (%q)", out)
	}
	return facts{
		home:      lines[0],
		arch:      goArch(strings.TrimSpace(lines[1])),
		serverSum: strings.TrimSpace(lines[2]),
		dotfiles:  lines[3] == "yes",
	}, nil
}

// putRemote writes data to an absolute path inside the container, in one
// step and with the given mode. The path and mode are arguments to a fixed
// script; nothing from castra is spliced into shell source.
func putRemote(ctx context.Context, eng engine.Engine, st workspace.State, path, mode string, data []byte) error {
	const script = `set -e; umask 077; mkdir -p "${1%/*}"; cat > "$1.new"; chmod "$2" "$1.new"; mv -f "$1.new" "$1"`
	_, err := eng.Exec(ctx, st.RemoteUser, st.ContainerID, bytes.NewReader(data), "sh", "-c", script, "sh", path, mode)
	return err
}

// writeRemoteEnv stores devcontainer.json's resolved remoteEnv where the
// server reads it for every session. It is rewritten on each `up`, so an
// edited remoteEnv applies after the next `castra up`.
func writeRemoteEnv(ctx context.Context, eng engine.Engine, st workspace.State, env map[string]*string) error {
	if env == nil {
		env = map[string]*string{}
	}
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return putRemote(ctx, eng, st, remoteEnvPath(st), "600", data)
}

// installServer streams a castra build (from serverFor) into the container,
// where it runs `castra server` for each session, with its sha256 beside it.
// Callers skip it when the container already has this build.
func installServer(ctx context.Context, eng engine.Engine, st workspace.State, srv binary, log io.Writer) error {
	bin := serverPath(st)
	fmt.Fprintf(log, "castra: installing the castra server in the container (%s)\n", bin)
	if err := putRemote(ctx, eng, st, bin, "755", srv.data); err != nil {
		return err
	}
	return putRemote(ctx, eng, st, bin+".sha256", "600", []byte(srv.sum))
}

func goArch(uname string) string {
	switch uname {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return uname
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
