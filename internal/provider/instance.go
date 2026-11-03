package provider

import (
	"fmt"
	"strconv"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/validate"
)

// Config keys that mark an instance as created by this provider. Deprovision and
// image cleanup act only on instances that carry them, because the provider's LXD
// certificate can also reach unrelated instances in the same project, such as
// omni-server in ops.
const (
	configProviderID = "user.omni.provider-id"
	configRequestID  = "user.omni.request-id"
	configRequestSet = "user.omni.machine-request-set"
)

// instanceName returns the LXD instance name for a machine request.
//
// The request ID is used as is: Omni makes it unique (<machine-set>-<random>), which
// keeps every step idempotent by name, and the same value becomes the Talos hostname.
// LXD instance names follow hostname rules, so a request ID that breaks them fails
// here instead of at create time.
func instanceName(requestID string) (string, error) {
	if err := validate.IsHostname(requestID); err != nil {
		return "", fmt.Errorf("machine request ID %q is not a valid LXD instance name: %w", requestID, err)
	}

	return requestID, nil
}

// prefixedName returns <prefix>-<n> for the lowest n >= 1 that is not in used.
//
// used holds the names of every instance in the project, not only this provider's:
// a foreign instance with a matching name blocks its number, so the provider never
// collides with it or adopts it. A gap, for example after a delete, is used again.
func prefixedName(prefix string, used map[string]struct{}) (string, error) {
	for n := 1; ; n++ {
		name := prefix + "-" + strconv.Itoa(n)
		if _, taken := used[name]; taken {
			continue
		}

		if err := validate.IsHostname(name); err != nil {
			return "", fmt.Errorf("instance name %q from name_prefix is not valid: %w", name, err)
		}

		return name, nil
	}
}

// foreignInstanceError means an instance that this request did not create holds the
// name. With name_prefix the provider picks another number; without it the request
// fails, because the name is fixed.
type foreignInstanceError struct {
	name, project string
}

func (e *foreignInstanceError) Error() string {
	return fmt.Sprintf("instance %s already exists in project %s and was not created for this machine request; delete or rename it", e.name, e.project)
}

// instanceMarkers are the identity config keys for a request's instance.
type instanceMarkers struct {
	ProviderID string
	RequestID  string
	RequestSet string
}

// ownedBy reports whether inst was created by this provider for this request.
func ownedBy(inst *api.Instance, m instanceMarkers) bool {
	return inst.Config[configProviderID] == m.ProviderID && inst.Config[configRequestID] == m.RequestID
}

// instanceRequest builds the create request. It is a pure function so tests can check
// the exact LXD config without a server.
//
// The instance is created stopped: its SMBIOS UUID must be mapped in Omni before it
// boots, because the join token does not carry the request ID.
func instanceRequest(data Data, name, imageFingerprint string, markers instanceMarkers) api.InstancesPost {
	config := map[string]string{
		// Talos's bootloader is not signed with keys that LXD's firmware trusts.
		"boot.mode": "uefi-nosecureboot",
		// Stateful migration needs a fixed device layout and adds nothing for nodes
		// that Kubernetes can drain.
		"migration.stateful": "false",
		// LXD only starts instances on host boot when this is set; nodes must come
		// back after a MicroCloud member restart.
		"boot.autostart": "true",
		"limits.cpu":     strconv.Itoa(data.CPU),
		"limits.memory":  fmt.Sprintf("%dMiB", data.MemoryMiB),

		configProviderID: markers.ProviderID,
		configRequestID:  markers.RequestID,
	}

	if markers.RequestSet != "" {
		config[configRequestSet] = markers.RequestSet
	}

	// The root disk is set on the instance, not left to profiles: the project's
	// default profile may have none (ops does not), and the size is per machine class.
	devices := map[string]map[string]string{
		"root": {
			"type": "disk",
			"path": "/",
			"pool": data.StoragePool,
			"size": fmt.Sprintf("%dGiB", data.DiskGiB),
		},
	}

	if data.Network != "" {
		// Named eth0 so it replaces the profile's NIC instead of adding a second one.
		devices["eth0"] = map[string]string{
			"type":    "nic",
			"network": data.Network,
			"name":    "eth0",
		}
	}

	return api.InstancesPost{
		Name: name,
		Type: api.InstanceTypeVM,
		// By fingerprint, not alias, so the instance gets exactly the image this
		// request resolved, even if the alias moves later.
		Source: api.InstanceSource{
			Type:        api.SourceTypeImage,
			Fingerprint: imageFingerprint,
		},
		InstancePut: api.InstancePut{
			Config:      config,
			Devices:     devices,
			Profiles:    data.Profiles,
			Description: "Talos node for Omni machine request " + markers.RequestID,
		},
	}
}
