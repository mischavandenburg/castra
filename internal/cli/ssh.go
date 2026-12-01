package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/mischavandenburg/castra/internal/engine"
	"github.com/mischavandenburg/castra/internal/server"
	"github.com/mischavandenburg/castra/internal/shell"
	"github.com/mischavandenburg/castra/internal/sshconfig"
	"github.com/mischavandenburg/castra/internal/workspace"
)

func newSSHCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ssh [workspace] [-- command...]",
		Short: "Open a shell in a workspace, or run a command there, with your agent forwarded",
		Long: `Open a shell in a workspace, or run a command there, with your agent forwarded.
Without a workspace name, castra shows a menu (or uses the only workspace there is).`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var name string
			var command []string
			switch dash := cmd.ArgsLenAtDash(); {
			case dash > 1:
				return errors.New("usage: castra ssh [workspace] [-- command...]")
			case dash == 0:
				command = args
			case len(args) > 0:
				name, command = args[0], args[1:]
			}
			var st workspace.State
			var err error
			if name == "" {
				st, err = chooseWorkspace(cmd, "Which workspace? (arrows or j/k, Enter, q to quit)", true)
			} else {
				st, err = workspace.Load(name)
			}
			if err != nil {
				return err
			}
			eng, err := engine.Detect(st.Engine)
			if err != nil {
				return err
			}
			running, err := eng.Running(cmd.Context(), st.ContainerID)
			if err != nil || !running {
				// Stopped or gone: bring the camp back up the normal way, which
				// also runs postStartCommand.
				if st, err = up(cmd.Context(), st.Folder, upFlags{name: st.Name}, cmd.ErrOrStderr()); err != nil {
					return err
				}
			}
			paths, err := sshconfig.DefaultPaths()
			if err != nil {
				return err
			}
			// The workspace you connect to follows the castra you run; if
			// that fails, the connection still goes through the block as it is.
			if self, err := selfPath(); err == nil {
				if moved, err := pointHere(paths, st.Name, self); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "castra: cannot point the SSH settings of workspace %q at this castra: %v\n", st.Name, err)
				} else if moved {
					fmt.Fprintf(cmd.ErrOrStderr(), "castra: the SSH settings of %s now name %s\n", st.Name, self)
				}
			}
			sshPath, err := sshPath()
			if err != nil {
				return err
			}
			argv := []string{"ssh", "-F", paths.Config}
			if len(command) > 0 && term.IsTerminal(int(os.Stdin.Fd())) {
				argv = append(argv, "-t")
			}
			argv = append(argv, st.Alias())
			if len(command) > 0 {
				argv = append(argv, shell.Join(command))
			}
			return syscall.Exec(sshPath, argv, os.Environ())
		},
	}
}

// newProxyCmd is what OpenSSH runs as ProxyCommand: it replaces itself with
// `podman exec -i` into the container's castra server, so SSH rides the
// exec's stdin and stdout and nothing listens on a port.
func newProxyCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "proxy <workspace>",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			argv, err := proxyArgv(cmd.Context(), args[0], cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return syscall.Exec(argv[0], argv, os.Environ())
		},
	}
}

// proxyArgv is the engine command the proxy replaces itself with: an exec
// into the server of the container the workspace's record names once any
// server refresh, and any wait for the lock it took, is over.
func proxyArgv(ctx context.Context, name string, log io.Writer) ([]string, error) {
	st, err := workspace.Load(name)
	if err != nil {
		return nil, err
	}
	eng, err := engine.Detect(st.Engine)
	if err != nil {
		return nil, err
	}
	running, err := eng.Running(ctx, st.ContainerID)
	if err != nil {
		return nil, err
	}
	if !running {
		return nil, fmt.Errorf("workspace %s is not running: run `castra up %s`", st.Name, st.Name)
	}
	if st, err = refreshServer(ctx, eng, st, log); err != nil {
		return nil, err
	}
	return eng.ExecArgs(st.RemoteUser, st.ContainerID,
		serverPath(st), "server", "--stdio",
		"--workdir", st.Workdir,
		"--workspace", st.Name,
		"--remote-env-file", remoteEnvPath(st),
	), nil
}

// refreshServer puts this castra's server in the container when the one
// recorded there is from another build, so a `castra` upgrade on the host
// never meets an older server that does not know its flags. Most connections
// cost hashing the server builds this castra could install; only the first
// after an upgrade asks the container for its architecture and copies the
// matching server in. It returns the workspace's record as it stands once
// any wait for the lock is over, which is the one to connect with: a
// `castra up` that held the lock may have replaced the container.
func refreshServer(ctx context.Context, eng engine.Engine, st workspace.State, log io.Writer) (workspace.State, error) {
	known, err := serverKnown(st.ServerSum)
	if err != nil || known {
		return st, err
	}
	held, err := workspace.Lock(st.Name)
	if err != nil {
		return st, err
	}
	defer func() { _ = held.Release() }()
	// Carry on from the record as it is now, not as it was before the wait,
	// so a stale copy is never probed against or saved over a newer one.
	if st, err = workspace.Load(st.Name); err != nil {
		return st, err
	}
	if st.Engine != "" && st.Engine != eng.Name {
		return st, fmt.Errorf("workspace %s moved to %s while this connection waited; connect again", st.Name, st.Engine)
	}
	if known, err := serverKnown(st.ServerSum); err != nil || known {
		return st, err
	}
	facts, err := probe(ctx, eng, st)
	if err != nil {
		return st, err
	}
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
	// Saved after every probe, even when nothing changed: test/e2e/run tells
	// a connection that probed from one that did not by this save.
	return st, workspace.Save(st)
}

// newServerCmd runs inside the container. Its stdout is the SSH stream, so
// nothing else may ever be written there.
func newServerCmd() *cobra.Command {
	var stdio bool
	var workdir, workspaceName, remoteEnvFile string
	cmd := &cobra.Command{
		Use:    "server",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !stdio {
				return errors.New("castra server only runs with --stdio")
			}
			var remoteEnv map[string]*string
			if remoteEnvFile != "" {
				b, err := os.ReadFile(remoteEnvFile)
				switch {
				case errors.Is(err, os.ErrNotExist): // written by `castra up`; older containers lack it
				case err != nil:
					return err
				default:
					if err := json.Unmarshal(b, &remoteEnv); err != nil {
						return fmt.Errorf("%s: %w", remoteEnvFile, err)
					}
				}
			}
			return server.ServeStdio(server.Options{
				Workdir:   workdir,
				Workspace: workspaceName,
				RemoteEnv: remoteEnv,
			})
		},
	}
	cmd.Flags().BoolVar(&stdio, "stdio", false, "speak SSH on stdin and stdout")
	cmd.Flags().StringVar(&workdir, "workdir", "", "directory sessions start in")
	cmd.Flags().StringVar(&workspaceName, "workspace", "", "workspace name, exported as CASTRA_WORKSPACE")
	cmd.Flags().StringVar(&remoteEnvFile, "remote-env-file", "", "JSON file with devcontainer.json's resolved remoteEnv")
	return cmd
}
