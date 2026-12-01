//go:build castra_embed

package servers

import _ "embed"

// The two files never exist in the checkout: scripts/release builds them and
// hands them to the release builds through go build's -overlay. A build with
// the tag but without them fails to compile, and castra refuses to install a
// server that is empty, so no build ever puts an empty server in a container.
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
