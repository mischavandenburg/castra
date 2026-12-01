package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNameFromFolder(t *testing.T) {
	cases := map[string]string{
		"/home/u/shop-v2":         "shop-v2",
		"/home/u/My Project":      "my-project",
		"/src/api_server.v2":      "api-server-v2",
		"/src/--weird--":          "weird",
		"relative/Dir With Space": "dir-with-space",
	}
	for in, want := range cases {
		got, err := NameFromFolder(in)
		if err != nil || got != want {
			t.Errorf("NameFromFolder(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := NameFromFolder("/src/___"); err == nil {
		t.Error("a name with no usable characters was accepted")
	}
}

func TestSaveLoadAll(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if _, err := Load("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing workspace: %v", err)
	}
	for _, n := range []string{"zeta", "alpha"} {
		if err := Save(State{Name: n, ContainerID: "id-" + n}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := All()
	if err != nil || len(all) != 2 || all[0].Name != "alpha" || all[1].ContainerID != "id-zeta" {
		t.Fatalf("All() = %+v, %v", all, err)
	}
	if err := Delete("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := Delete("alpha"); err != nil {
		t.Fatalf("deleting twice: %v", err)
	}
	if all, _ := All(); len(all) != 1 || all[0].Name != "zeta" {
		t.Fatalf("after delete: %+v", all)
	}
}

// TestStrayFilesAreNoRecords: a file in the records folder whose name castra
// would not make is not listed, a name with a path in it is not found, and a
// record that names another workspace than its file is refused.
func TestStrayFilesAreNoRecords(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := Save(State{Name: "ws1", ContainerID: "id-ws1"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, "castra", "workspaces")
	// macOS ignores case in file names, so no stray name here may differ from
	// ws1 only by case: it would be ws1.json itself.
	for file, body := range map[string]string{
		"ws1 (conflict).json": `{"name": "ws1"}`,
		"Other.json":          `{"name": "Other"}`,
		"copy.json":           `{"name": "ws1"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	names, err := Names()
	if err != nil || strings.Join(names, ",") != "copy,ws1" {
		t.Errorf("Names() = %q, %v; want copy and ws1 only", names, err)
	}
	if _, err := Load("copy"); !errors.Is(err, ErrOtherWorkspace) {
		t.Errorf("Load(copy), a record naming ws1 = %v, want ErrOtherWorkspace", err)
	}
	// One backup copy does not break castra list and the menus.
	if all, err := All(); err != nil || len(all) != 1 || all[0].Name != "ws1" {
		t.Errorf("All() = %+v, %v; want ws1 alone", all, err)
	}
	for _, name := range []string{"../workspaces/ws1", "Ws1", "ws1 (conflict)"} {
		if _, err := Load(name); !errors.Is(err, ErrNotFound) {
			t.Errorf("Load(%q) = %v, want ErrNotFound", name, err)
		}
	}
	if st, err := Load("ws1"); err != nil || st.ContainerID != "id-ws1" {
		t.Errorf("Load(ws1) = %+v, %v", st, err)
	}
}
