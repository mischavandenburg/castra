package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mischavandenburg/castra/internal/servers"
)

// withServers makes castra behave as a build carrying these Linux servers
// (nil: a build without them, as `go install` makes) for one test.
func withServers(t *testing.T, m map[string][]byte) {
	t.Helper()
	old := servers.Linux
	servers.Linux = m
	t.Cleanup(func() { servers.Linux = old })
}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestServerForTakesTheContainersBuild(t *testing.T) {
	builds := map[string][]byte{"amd64": []byte("linux/amd64 castra"), "arm64": []byte("linux/arm64 castra")}
	withServers(t, builds)
	for _, arch := range []string{"amd64", "arm64"} {
		srv, err := serverFor(arch)
		if err != nil {
			t.Fatalf("serverFor(%s): %v", arch, err)
		}
		if string(srv.data) != string(builds[arch]) {
			t.Errorf("serverFor(%s) gave %q, want %q", arch, srv.data, builds[arch])
		}
		if srv.sum != sumOf(builds[arch]) {
			t.Errorf("serverFor(%s) sum %s, want the sha256 of its bytes", arch, srv.sum)
		}
	}
	_, err := serverFor("riscv64")
	if err == nil || !strings.Contains(err.Error(), `the container is "riscv64", and castra's server runs in amd64 and arm64 containers`) {
		t.Errorf("serverFor(riscv64) = %v, want the refusal naming both architectures", err)
	}
	// The architecture is the container's own answer: a container must not
	// get an escape sequence through to the user's terminal.
	_, err = serverFor("\x1b]0;owned\x07")
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\x07") {
		t.Errorf("serverFor(an escape sequence) = %q, want a refusal with the bytes quoted", err)
	}
}

// TestServerForRefusesAnEmptyServer: a build with -tags castra_embed and empty
// server files compiles; castra must refuse to install a 0-byte server.
func TestServerForRefusesAnEmptyServer(t *testing.T) {
	withServers(t, map[string][]byte{"amd64": {}, "arm64": []byte("linux/arm64 castra")})
	if _, err := serverFor("amd64"); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("serverFor(amd64) with an empty server = %v, want the refusal", err)
	}
	if _, err := serverFor("arm64"); err != nil {
		t.Errorf("serverFor(arm64): %v", err)
	}
}

// TestUpRefusesWithoutServersOffLinux: a build without the Linux servers on a
// host that is not Linux stops before it reads or builds anything. ci.yml
// runs the unit tests on macOS, where this one runs. With no engine on PATH
// and a state directory of its own, a refusal that came too late fails here
// on any Mac, without touching the user's castra state or starting a build.
func TestUpRefusesWithoutServersOffLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("the refusal is for hosts that are not Linux")
	}
	t.Setenv("PATH", "")
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	withServers(t, nil)
	_, err := up(context.Background(), t.TempDir(), upFlags{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "carries no Linux server") {
		t.Fatalf("up on %s without servers = %v, want the refusal", runtime.GOOS, err)
	}
	if _, err := os.Stat(filepath.Join(state, "castra")); err == nil {
		t.Error("up wrote castra's state before refusing")
	}
}

func TestServerForWithoutServersCopiesItself(t *testing.T) {
	withServers(t, nil)
	srv, err := serverFor(runtime.GOARCH)
	if runtime.GOOS != "linux" {
		if err == nil || !strings.Contains(err.Error(), "cannot run in a Linux container") {
			t.Fatalf("serverFor on %s without servers = %v, want the refusal", runtime.GOOS, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("serverFor(%s): %v", runtime.GOARCH, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if srv.sum != sumOf(want) {
		t.Errorf("serverFor without servers did not give this executable (sum %s, want %s)", srv.sum, sumOf(want))
	}
}

func TestCopySelfErr(t *testing.T) {
	cases := []struct {
		goos, goarch, arch string
		want               string // "" means allowed
	}{
		{"linux", "amd64", "amd64", ""},
		{"linux", "arm64", "arm64", ""},
		{"linux", "amd64", "arm64", `the container is "arm64" and this castra is amd64`},
		{"linux", "arm64", "amd64", `the container is "amd64" and this castra is arm64`},
		{"darwin", "arm64", "arm64", "a darwin binary cannot run in a Linux container"},
		{"darwin", "amd64", "amd64", "a darwin binary cannot run in a Linux container"},
	}
	for _, c := range cases {
		err := copySelfErr(c.goos, c.goarch, c.arch)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("copySelfErr(%s, %s, %s) = %v, want nil", c.goos, c.goarch, c.arch, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("copySelfErr(%s, %s, %s) = %v, want %q", c.goos, c.goarch, c.arch, err, c.want)
		case c.want != "" && !strings.Contains(err.Error(), installRelease):
			t.Errorf("copySelfErr(%s, %s, %s) = %v, want it to name the fix", c.goos, c.goarch, c.arch, err)
		}
	}
}

func TestServerKnown(t *testing.T) {
	builds := map[string][]byte{"amd64": []byte("linux/amd64 castra"), "arm64": []byte("linux/arm64 castra")}
	withServers(t, builds)
	for arch, b := range builds {
		if ok, err := serverKnown(sumOf(b)); err != nil || !ok {
			t.Errorf("serverKnown(sum of the %s build) = %v, %v; want true", arch, ok, err)
		}
	}
	for _, sum := range []string{"", sumOf([]byte("another build"))} {
		if ok, err := serverKnown(sum); err != nil || ok {
			t.Errorf("serverKnown(%q) = %v, %v; want false", sum, ok, err)
		}
	}

	withServers(t, nil)
	self, err := readSelf()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := serverKnown(self.sum); err != nil || !ok {
		t.Errorf("serverKnown(own sum) without servers = %v, %v; want true", ok, err)
	}
	if ok, err := serverKnown(sumOf(builds["amd64"])); err != nil || ok {
		t.Errorf("serverKnown(an embedded build's sum) without servers = %v, %v; want false", ok, err)
	}
}
