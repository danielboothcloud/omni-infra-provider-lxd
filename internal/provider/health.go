package provider

import (
	"context"
	"fmt"
)

// HealthCheck reports whether LXD trusts the provider and every allowed project is
// readable. Omni shows the error on the provider, so a revoked certificate or a
// missing project grant is visible before a machine request fails.
func (p *Provisioner) HealthCheck(ctx context.Context) error {
	server, err := p.lxd.GetServer(ctx)
	if err != nil {
		return fmt.Errorf("LXD is unreachable: %w", err)
	}

	if server.Auth != "trusted" {
		return fmt.Errorf("LXD does not trust the provider certificate (auth %q)", server.Auth)
	}

	for _, project := range p.allowedProjects {
		if _, err = p.lxd.ListInstances(ctx, project); err != nil {
			return fmt.Errorf("cannot read LXD project %s: %w", project, err)
		}
	}

	return nil
}
