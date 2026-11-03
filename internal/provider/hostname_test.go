package provider

import (
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/configpatcher"
	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// metalMode is the validation mode of a Talos VM: installed to disk, not in a container.
type metalMode struct{}

func (metalMode) String() string        { return "metal" }
func (metalMode) RequiresInstall() bool { return true }
func (metalMode) InContainer() bool     { return false }

// TestHostnamePatchMergesIntoGeneratedConfig applies the patch as Omni does: onto a
// generated config whose HostnameConfig already has auto: stable.
func TestHostnamePatchMergesIntoGeneratedConfig(t *testing.T) {
	t.Parallel()

	input, err := generate.NewInput("ops", "https://ops.example:6443", "1.35.0",
		generate.WithVersionContract(config.TalosVersion1_14))
	require.NoError(t, err)

	generated, err := input.Config(machine.TypeWorker)
	require.NoError(t, err)

	// The precondition for the bug: without this, the test proves nothing.
	require.NotNil(t, generated.NetworkHostnameConfig())
	require.Equal(t, nethelpers.AutoHostnameKindStable, generated.NetworkHostnameConfig().AutoHostname())

	data, err := hostnamePatch("ops-workers-abc123")
	require.NoError(t, err)

	patch, err := configpatcher.LoadPatch(data)
	require.NoError(t, err)

	out, err := configpatcher.Apply(configpatcher.WithConfig(generated), []configpatcher.Patch{patch})
	require.NoError(t, err)

	merged, err := out.Config()
	require.NoError(t, err)

	// Before the patch set auto: off, this failed with "'auto' and 'hostname' cannot be
	// set at the same time", and Omni reported the same error for every machine.
	_, err = merged.ValidateAsClient(metalMode{})
	require.NoError(t, err)

	hostname := merged.NetworkHostnameConfig()
	require.NotNil(t, hostname)
	assert.Equal(t, "ops-workers-abc123", hostname.Hostname())
	assert.Equal(t, nethelpers.AutoHostnameKindOff, hostname.AutoHostname())
}

func TestHostnamePatch(t *testing.T) {
	t.Parallel()

	data, err := hostnamePatch("ops-workers-abc123")
	require.NoError(t, err)

	assert.Contains(t, string(data), "kind: HostnameConfig")

	// Talos must accept the document as is.
	cfg, err := configloader.NewFromBytes(data)
	require.NoError(t, err)

	hostname := cfg.NetworkHostnameConfig()
	require.NotNil(t, hostname)
	assert.Equal(t, "ops-workers-abc123", hostname.Hostname())
}

func TestHostnamePatchID(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "ops-workers-abc123-hostname", hostnamePatchID("ops-workers-abc123"))
}
