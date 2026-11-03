// Package version holds build information set through -ldflags.
package version

// Set at build time with -X; the defaults mark a local build.
var (
	Name = "omni-infra-provider-lxd"
	Tag  = "dev"
	SHA  = "unknown"
)
