package provider

import (
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
