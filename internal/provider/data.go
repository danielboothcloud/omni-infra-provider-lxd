// Package provider implements the Omni provisioner for LXD.
package provider

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// Schema is the machine-class schema Omni shows for this provider. Keep it in step
// with Data.
//
//go:embed schema.json
var Schema string

const (
	defaultStoragePool = "default"
	defaultProfile     = "default"

	// Talos needs at least 2 GiB of memory and 10 GiB of disk.
	minMemoryMiB  = 2048
	minDiskGiB    = 10
	minCPUs       = 1
	maxNameLength = 63

	// nameSuffixRoom is the room name_prefix leaves for "-<n>": a hyphen and up to
	// four digits.
	nameSuffixRoom      = 5
	maxNamePrefixLength = maxNameLength - nameSuffixRoom
)

// namePrefixPattern is a hostname label in lower case. Kubernetes lowercases the
// hostname for the node name, so an upper-case prefix would give a node name that
// differs from the LXD instance name.
var namePrefixPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Data is the machine-class provider data.
//
// Omni stores it as YAML, so the tags are YAML tags.
type Data struct {
	Project     string `yaml:"project"`
	StoragePool string `yaml:"storage_pool,omitempty"`
	Network     string `yaml:"network,omitempty"`
	Target      string `yaml:"target,omitempty"`
	// Profiles is a pointer-free slice on purpose: nil means "not set" and takes the
	// default, while an explicit empty list means "no profiles".
	Profiles  []string `yaml:"profiles,omitempty"`
	CPU       int      `yaml:"cpu"`
	MemoryMiB uint64   `yaml:"memory"`
	DiskGiB   int      `yaml:"disk_size"`
	// NamePrefix, when set, names instances <name_prefix>-<n> with the lowest free n,
	// instead of by request ID.
	NamePrefix string `yaml:"name_prefix,omitempty"`
}

// withDefaults returns a copy with optional fields filled in.
func (d Data) withDefaults() Data {
	if d.StoragePool == "" {
		d.StoragePool = defaultStoragePool
	}

	if d.Profiles == nil {
		d.Profiles = []string{defaultProfile}
	}

	return d
}

// validate checks d after withDefaults. The schema already enforces most of this, but
// Omni does not guarantee that provider data matches the schema, and a bad value
// should fail the request with a clear message, not as an LXD error mid-create.
func (d Data) validate(allowedProjects []string) error {
	var errs []error

	switch {
	case d.Project == "":
		errs = append(errs, errors.New("project is required"))
	case !slices.Contains(allowedProjects, d.Project):
		// The allowlist keeps a machine class from aiming the provider at a project it
		// was not meant to manage, even when its LXD certificate could reach it.
		errs = append(errs, fmt.Errorf("project %q is not in the provider's allowed projects %v", d.Project, allowedProjects))
	}

	if d.CPU < minCPUs {
		errs = append(errs, fmt.Errorf("cpu must be at least %d", minCPUs))
	}

	if d.MemoryMiB < minMemoryMiB {
		errs = append(errs, fmt.Errorf("memory must be at least %d MiB", minMemoryMiB))
	}

	if d.DiskGiB < minDiskGiB {
		errs = append(errs, fmt.Errorf("disk_size must be at least %d GiB", minDiskGiB))
	}

	if d.NamePrefix != "" {
		if err := validateNamePrefix(d.NamePrefix); err != nil {
			errs = append(errs, err)
		}
	}

	// Without either, the VM gets no NIC and can never reach Omni.
	if len(d.Profiles) == 0 && d.Network == "" {
		errs = append(errs, errors.New("set network, or profiles with a NIC: an empty profile list leaves the VM without one"))
	}

	return errors.Join(errs...)
}

func validateNamePrefix(prefix string) error {
	if len(prefix) > maxNamePrefixLength {
		return fmt.Errorf("name_prefix must be at most %d characters, to leave room for -<n>", maxNamePrefixLength)
	}

	if !namePrefixPattern.MatchString(prefix) {
		return fmt.Errorf("name_prefix %q must contain only lower-case letters, digits and hyphens, and must not start or end with a hyphen", prefix)
	}

	return nil
}
