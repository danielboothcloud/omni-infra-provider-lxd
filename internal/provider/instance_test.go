package provider

import (
	"strings"
	"testing"

	"github.com/canonical/lxd/shared/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstanceName(t *testing.T) {
	t.Parallel()

	name, err := instanceName("ops-control-planes-k3x9qa")
	require.NoError(t, err)
	assert.Equal(t, "ops-control-planes-k3x9qa", name)

	for _, bad := range []string{
		"",
		"has.dot-abc123",
		"has_underscore-abc123",
		"12345",
		strings.Repeat("a", 64),
	} {
		_, err = instanceName(bad)
		assert.Error(t, err, "request ID %q", bad)
	}
}

func TestPrefixedName(t *testing.T) {
	t.Parallel()

	used := func(names ...string) map[string]struct{} {
		m := map[string]struct{}{}
		for _, n := range names {
			m[n] = struct{}{}
		}

		return m
	}

	tests := []struct {
		name string
		used map[string]struct{}
		want string
	}{
		{name: "empty project", used: used(), want: "ops-cp-1"},
		{name: "first gap", used: used("ops-cp-1", "ops-cp-3"), want: "ops-cp-2"},
		{name: "no gap", used: used("ops-cp-1", "ops-cp-2"), want: "ops-cp-3"},
		{name: "freed first number", used: used("ops-cp-2", "ops-cp-3"), want: "ops-cp-1"},
		// Only the exact name blocks a number.
		{name: "other names", used: used("ops-cp-01", "ops-cp", "ops-cp-1a", "omni-server"), want: "ops-cp-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			name, err := prefixedName("ops-cp", tt.used)
			require.NoError(t, err)
			assert.Equal(t, tt.want, name)
		})
	}
}

func TestPrefixedNameFitsHostnameRules(t *testing.T) {
	t.Parallel()

	prefix := strings.Repeat("a", maxNamePrefixLength)

	name, err := prefixedName(prefix, nil)
	require.NoError(t, err)
	assert.Len(t, name, maxNamePrefixLength+2)
}

func TestInstanceRequest(t *testing.T) {
	t.Parallel()

	data := Data{
		Project:   "ops",
		CPU:       3,
		MemoryMiB: 12288,
		DiskGiB:   30,
		Network:   "ops-ovn",
	}.withDefaults()

	markers := instanceMarkers{ProviderID: "lxd", RequestID: "ops-workers-abc123", RequestSet: "ops-workers"}

	req := instanceRequest(data, "ops-workers-abc123", "f00d", markers)

	assert.Equal(t, "ops-workers-abc123", req.Name)
	assert.Equal(t, api.InstanceTypeVM, req.Type)
	assert.False(t, req.Start, "the UUID must be mapped before the VM boots")
	assert.Equal(t, api.InstanceSource{Type: api.SourceTypeImage, Fingerprint: "f00d"}, req.Source)
	assert.Equal(t, []string{"default"}, req.Profiles)

	assert.Equal(t, map[string]string{
		"boot.mode":                     "uefi-nosecureboot",
		"migration.stateful":            "false",
		"boot.autostart":                "true",
		"limits.cpu":                    "3",
		"limits.memory":                 "12288MiB",
		"user.omni.provider-id":         "lxd",
		"user.omni.request-id":          "ops-workers-abc123",
		"user.omni.machine-request-set": "ops-workers",
	}, req.Config)

	assert.Equal(t, map[string]map[string]string{
		"root": {"type": "disk", "path": "/", "pool": "default", "size": "30GiB"},
		"eth0": {"type": "nic", "network": "ops-ovn", "name": "eth0"},
	}, req.Devices)
}

func TestInstanceRequestWithoutNetworkOrSet(t *testing.T) {
	t.Parallel()

	data := Data{Project: "ops", CPU: 2, MemoryMiB: 4096, DiskGiB: 20}.withDefaults()

	req := instanceRequest(data, "manual-abc123", "f00d", instanceMarkers{ProviderID: "lxd", RequestID: "manual-abc123"})

	assert.NotContains(t, req.Devices, "eth0", "the NIC comes from the profiles")
	assert.NotContains(t, req.Config, configRequestSet)
}

func TestOwnedBy(t *testing.T) {
	t.Parallel()

	markers := instanceMarkers{ProviderID: "lxd", RequestID: "ops-workers-abc123"}

	owned := &api.Instance{Config: map[string]string{
		configProviderID: "lxd",
		configRequestID:  "ops-workers-abc123",
	}}
	assert.True(t, ownedBy(owned, markers))

	// omni-server shares the project but carries no markers.
	assert.False(t, ownedBy(&api.Instance{}, markers))

	otherProvider := &api.Instance{Config: map[string]string{
		configProviderID: "lxd-prod",
		configRequestID:  "ops-workers-abc123",
	}}
	assert.False(t, ownedBy(otherProvider, markers))
}
