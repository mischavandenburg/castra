# Tested versions

What castra has been tested on, with the versions that ran. Other versions probably work; these are the ones someone checked.

## Linux, on every push and every release

The end-to-end suite (`test/e2e/run --strict`, 102 checks on Podman and 97 on Docker) runs in GitHub Actions. These are the versions from the [v0.2.1 release run](https://github.com/mischavandenburg/castra/actions/runs/52717156974) on 2026-12-30, with devcontainer CLI 0.93.0:

| System | CPU | Engine |
|---|---|---|
| Ubuntu 24.04 | amd64, arm64 | Podman 4.9.3 (rootless) |
| Ubuntu 24.04 | amd64, arm64 | Docker 28.0.4 |
| Ubuntu 26.04 | amd64 | Podman 5.7.0 (rootless) |
| Ubuntu 26.04 | amd64 | Docker 29.4.2 |

castra was developed on Fedora 43 with SELinux enforcing, on rootless Podman 5.8.8 and Docker 29.8.2. v0.2.1 passed the same suite there, with devcontainer CLI 0.89.0.

On Podman the devcontainer CLI can hang after "Container started" ([devcontainers/cli issue 1236](https://github.com/devcontainers/cli/issues/1236)). Since v0.2.1 `castra up` notices and finishes by itself, and the suite checks that on every Podman system above.

## macOS, by hand

| Date | castra | Mac | Engine | devcontainer CLI |
|---|---|---|---|---|
| 2026-12-29 | v0.2.0-rc.2 | macOS 15.6.1, Apple Silicon | Rancher Desktop with dockerd (moby), Docker client 29.6.2-rd, server 29.1.3 | 0.93.0 |

Checked there: `castra up`, `castra ssh`, the Mac's ssh-agent inside the container (a key on a YubiKey), a file made in the container belonging to the Mac user, and plain `ssh <name>.castra`.

Not tested yet: a session left idle for an hour on a Mac, Podman machine and Docker Desktop ([#1](https://github.com/mischavandenburg/castra/issues/1)), and an Intel Mac with a container engine. Every release is installed and started on GitHub's Apple Silicon and Intel macOS runners, which have no engine.
