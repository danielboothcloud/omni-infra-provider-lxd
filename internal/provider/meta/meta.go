// Package meta holds provider-wide identifiers.
package meta

// ProviderID is a variable, not a constant, because --id overrides it before any
// resource type is built: Omni derives the state resource type and namespace from it.
var ProviderID = "lxd"
