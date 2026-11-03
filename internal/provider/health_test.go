package provider

import (
	"net/http"
	"testing"

	"github.com/canonical/lxd/shared/api"
	"github.com/stretchr/testify/assert"

	"github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/lxd/lxdtest"
)

func TestHealthCheck(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newTestProvisioner(fake)

	assert.NoError(t, p.HealthCheck(t.Context()))

	fake.Server.Auth = "untrusted"
	assert.ErrorContains(t, p.HealthCheck(t.Context()), `auth "untrusted"`)

	fake.Server.Auth = "trusted"
	fake.Fail["ListInstances"] = api.StatusErrorf(http.StatusForbidden, "User does not have permission for project")
	assert.ErrorContains(t, p.HealthCheck(t.Context()), "cannot read LXD project ops")
}
