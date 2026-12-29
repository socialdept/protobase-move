// Package version holds the release version, set at build time with
// -ldflags "-X github.com/socialdept/protobase-move/internal/version.Version=v0.1.0".
package version

// Version is the release this binary was built from. A local build reports "dev".
var Version = "dev"
