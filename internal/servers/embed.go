//go:build castra_embed

package servers

import _ "embed"

// The two files are written by scripts/release just before it builds the
// release binaries and are never committed. A build with the tag but without
// them fails to compile, so a release binary can never come out empty.
var (
	//go:embed linux_amd64
	linuxAMD64 []byte
	//go:embed linux_arm64
	linuxARM64 []byte
)

// Linux maps a GOARCH to the castra build for linux on that architecture.
var Linux = map[string][]byte{
	"amd64": linuxAMD64,
	"arm64": linuxARM64,
}
