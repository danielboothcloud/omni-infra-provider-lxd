package provider

import (
	"fmt"

	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
)

// hostnamePatchID names the config patch for a request. Omni turns the provider's
// patch request into a machine config patch with the same ID, so it must be unique
// across all requests.
func hostnamePatchID(requestID string) string {
	return requestID + "-hostname"
}

// hostnamePatch returns a Talos HostnameConfig document that sets the hostname.
//
// OVN DHCP sends no hostname and there is no cidata disk, so without this patch Talos
// names the node talos-xxx-yyy. The multi-document form is used because Omni
// generates documents that conflict with the v1alpha1 machine.network.hostname field.
//
// The patch sets auto: off explicitly. Omni's generated config already holds a
// HostnameConfig with auto: stable, and the patch merges into that document. Talos
// rejects a document with both auto and hostname, unless auto is off.
func hostnamePatch(hostname string) ([]byte, error) {
	cfg := network.NewHostnameConfigV1Alpha1()
	cfg.ConfigAuto = new(nethelpers.AutoHostnameKindOff)
	cfg.ConfigHostname = hostname

	ctr, err := container.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("build hostname config: %w", err)
	}

	data, err := ctr.EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return nil, fmt.Errorf("encode hostname config: %w", err)
	}

	return data, nil
}
