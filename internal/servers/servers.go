//go:build !castra_embed

// Package servers holds the Linux builds of castra that a release binary
// carries, one per architecture, to install in containers as the server. A
// macOS host cannot install itself in a Linux container, and a Linux host can
// only install itself in a container of its own architecture, so release
// builds embed both (scripts/release builds them first and passes
// -tags castra_embed).
//
// This file is the build without that tag, which is what `go install` makes.
// It carries no servers, so castra copies its own executable instead.
package servers

// Linux maps a GOARCH to the castra build for linux on that architecture.
// It is empty in builds without -tags castra_embed.
var Linux map[string][]byte
