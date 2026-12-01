// Package workspace holds what castra remembers about each workspace: a host
// folder with a devcontainer, and the container castra made from it.
package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/mischavandenburg/castra/internal/atomic"
	"github.com/mischavandenburg/castra/internal/lock"
)

// Label marks every container castra manages; its value is the workspace name.
const Label = "castra.workspace"

// MarkerEnv is what tells dotfiles and scripts they run in a devcontainer:
// REMOTE_CONTAINERS is the VS Code and DevPod convention (DevPod also sets
// DEVPOD and DEVPOD_WORKSPACE_ID, which CASTRA and CASTRA_WORKSPACE mirror).
// Lifecycle commands and every SSH session get these.
func MarkerEnv(name string) []string {
	return []string{"REMOTE_CONTAINERS=true", "CASTRA=true", "CASTRA_WORKSPACE=" + name}
}

// State is the record castra keeps per workspace.
type State struct {
	Name        string `json:"name"`
	Folder      string `json:"folder"`
	Engine      string `json:"engine"`
	ContainerID string `json:"containerId"`
	RemoteUser  string `json:"remoteUser"`
	RemoteHome  string `json:"remoteHome"`
	Workdir     string `json:"workdir"`
	// ServerSum is the sha256 of the castra server installed in the
	// container; a connection from another build installs its own first.
	ServerSum string `json:"serverSum,omitempty"`
}

// Alias is the SSH host name of the workspace.
func (s State) Alias() string { return s.Name + ".castra" }

var unsafeChars = regexp.MustCompile(`[^a-z0-9-]+`)

// NameFromFolder derives a workspace name from a folder: its base name,
// lower-cased, with anything that is not a letter, digit or dash replaced.
func NameFromFolder(folder string) (string, error) {
	return CleanName(filepath.Base(folder))
}

// CleanName makes s usable as a workspace name and SSH host name.
func CleanName(s string) (string, error) {
	n := strings.Trim(unsafeChars.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if n == "" {
		return "", fmt.Errorf("cannot make a workspace name from %q; pass --name", s)
	}
	return n, nil
}

// StateDir is where castra keeps workspace records and locks.
func StateDir() (string, error) {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "castra"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "castra"), nil
}

func recordPath(name string) (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "workspaces", name+".json"), nil
}

// Lock serializes `up`, `stop` and `delete` on one workspace. Lock files are
// never removed: a run waiting on an unlinked file would get a lock nobody
// else can see, so they stay in the state directory, empty.
func Lock(name string) (*lock.Lock, error) {
	path, err := lockPath(name)
	if err != nil {
		return nil, err
	}
	return lock.Acquire(path)
}

// TryLock is Lock without the wait: lock.ErrBusy when another run holds it.
func TryLock(name string) (*lock.Lock, error) {
	path, err := lockPath(name)
	if err != nil {
		return nil, err
	}
	return lock.TryAcquire(path)
}

func lockPath(name string) (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, name+".lock"), nil
}

// ErrNotFound means castra has no record of the workspace.
var ErrNotFound = errors.New("workspace not found")

// ErrOtherWorkspace means a record file holds another workspace's record, as
// a backup or sync copy of a record does.
var ErrOtherWorkspace = errors.New("the file holds another workspace's record")

// Load reads the record of one workspace. A name castra would not make has
// no record, and a record that names another workspace than its file name is
// an error, so a stray or edited file is never taken for a workspace.
func Load(name string) (State, error) {
	if clean, err := CleanName(name); err != nil || clean != name {
		return State{}, fmt.Errorf("%w: %q (run `castra up` in its folder first)", ErrNotFound, name)
	}
	p, err := recordPath(name)
	if err != nil {
		return State{}, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, fmt.Errorf("%w: %s (run `castra up` in its folder first)", ErrNotFound, name)
	}
	if err != nil {
		return State{}, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return State{}, fmt.Errorf("read %s: %w", p, err)
	}
	if s.Name != name {
		return State{}, fmt.Errorf("%w: %s holds the record of workspace %q, not %s", ErrOtherWorkspace, p, s.Name, name)
	}
	return s, nil
}

// Save writes the record of one workspace.
func Save(s State) error {
	p, err := recordPath(s.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return atomic.WriteFile(p, append(b, '\n'), 0o600)
}

// Delete removes the record of one workspace.
func Delete(name string) error {
	p, err := recordPath(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Names lists the workspaces castra has a record of, sorted, without reading
// the records. A file whose name castra would not make, such as a sync
// conflict's copy or an editor's backup, is not a record.
func Names() ([]string, error) {
	dir, err := StateDir()
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(dir, "workspaces", "*.json"))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		if clean, err := CleanName(name); err == nil && clean == name {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// All reads every workspace record, sorted by name. A file holding a copy of
// another workspace's record is skipped, so one backup copy cannot break
// `castra list` and the menus; any other unreadable record is an error.
func All() ([]State, error) {
	names, err := Names()
	if err != nil {
		return nil, err
	}
	var out []State
	for _, name := range names {
		s, err := Load(name)
		if errors.Is(err, ErrOtherWorkspace) {
			continue // a copy of another record, not a workspace of its own
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
