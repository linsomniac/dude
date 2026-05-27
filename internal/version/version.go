// Package version exposes the build version. Override at link time with:
//
//	-ldflags "-X github.com/jafo/dude/internal/version.Version=v0.1.0"
package version

// Version is the build version string. Default "0.0.0-dev" for unstamped builds.
var Version = "0.0.0-dev"
