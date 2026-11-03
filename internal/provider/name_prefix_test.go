package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/canonical/lxd/shared/api"
	"github.com/cosi-project/runtime/pkg/resource/rtestutils"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/infra"
	infrares "github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/lxd/lxdtest"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider/meta"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider/resources"
)

const prefixedData = providerData + "name_prefix: ops-cp\n"

// otherRequestInstance returns an instance that this provider created for requestID.
func otherRequestInstance(name, requestID string) api.Instance {
	return api.Instance{Name: name, StatusCode: api.Running, Config: map[string]string{
		configProviderID: meta.ProviderID,
		configRequestID:  requestID,
	}}
}

// foreignInstance returns an instance without the provider's markers, as omni-server is.
func foreignInstance(name string) api.Instance {
	return api.Instance{Name: name, StatusCode: api.Running}
}

// provisionOne creates a request and waits until Omni reports it provisioned.
func provisionOne(ctx context.Context, t *testing.T, st state.State, id string) {
	t.Helper()

	require.NoError(t, st.Create(ctx, newMachineRequest(id, prefixedData)))

	rtestutils.AssertResources(ctx, t, st, []string{id}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})
}

// assertNamed checks that the request's stored name, LXD instance and hostname patch
// all use name.
func assertNamed(ctx context.Context, t *testing.T, st state.State, fake *lxdtest.Fake, id, name string) {
	t.Helper()

	rtestutils.AssertResources(ctx, t, st, []string{id}, func(m *resources.Machine, assert *assert.Assertions) {
		assert.Equal(name, m.TypedSpec().Value.InstanceName)
	})

	inst := fake.Instance(testProject, name)
	require.NotNil(t, inst, "instance %s", name)
	assert.Equal(t, id, inst.Config[configRequestID])
	assert.Equal(t, api.Running, inst.StatusCode)

	rtestutils.AssertResources(ctx, t, st, []string{hostnamePatchID(id)}, func(r *infrares.ConfigPatchRequest, assert *assert.Assertions) {
		data, err := r.TypedSpec().Value.GetUncompressedData()
		assert.NoError(err)
		assert.Contains(string(data.Data()), "hostname: "+name+"\n")
	})
}

func TestNamePrefixLowestFreeNumber(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	// Gaps at 1 and 3; numbers held by this provider's other requests.
	fake.AddInstance(testProject, otherRequestInstance("ops-cp-2", "ops-cp-old222"))
	fake.AddInstance(testProject, otherRequestInstance("ops-cp-4", "ops-cp-old444"))

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	// One at a time, so each request sees the previous one's instance.
	for _, tc := range []struct{ id, want string }{
		{"ops-cp-aaaaaa", "ops-cp-1"},
		{"ops-cp-bbbbbb", "ops-cp-3"},
		{"ops-cp-cccccc", "ops-cp-5"},
	} {
		provisionOne(ctx, t, st, tc.id)
		assertNamed(ctx, t, st, fake, tc.id, tc.want)
	}

	assert.Nil(t, fake.Instance(testProject, "ops-cp-aaaaaa"), "the request ID is not used as a name")
	assert.Equal(t, 3, fake.Calls("CreateInstance"))
}

func TestNamePrefixSkipsForeignInstance(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	// A VM and a container outside Omni: both hold their numbers, because containers
	// and VMs share the project's name space.
	fake.AddInstance(testProject, foreignInstance("ops-cp-1"))
	fake.AddInstance(testProject, api.Instance{Name: "ops-cp-2", Type: string(api.InstanceTypeContainer)})

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	provisionOne(ctx, t, st, testRequest)
	assertNamed(ctx, t, st, fake, testRequest, "ops-cp-3")

	// The foreign instances are neither adopted nor changed.
	assert.Empty(t, fake.Instance(testProject, "ops-cp-1").Config)
	assert.Empty(t, fake.Instance(testProject, "ops-cp-2").Config)

	rtestutils.Destroy[*infrares.MachineRequest](ctx, t, st, []string{testRequest})
	assert.Nil(t, fake.Instance(testProject, "ops-cp-3"))
	assert.NotNil(t, fake.Instance(testProject, "ops-cp-1"))
	assert.NotNil(t, fake.Instance(testProject, "ops-cp-2"))
}

func TestNamePrefixConcurrentRequestsGetDistinctNames(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()

	// Hold every create until all four requests have listed the project, so they all
	// pick ops-cp-1 and must recover from the collision.
	var (
		mu      sync.Mutex
		waiting = 4
		release = make(chan struct{})
	)

	fake.BeforeCreateInstance = func(string, api.InstancesPost) error {
		mu.Lock()
		if waiting > 0 {
			waiting--
			if waiting == 0 {
				close(release)
			}
		}
		mu.Unlock()

		<-release

		return nil
	}

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	ids := []string{"ops-cp-aaaaaa", "ops-cp-bbbbbb", "ops-cp-cccccc", "ops-cp-dddddd"}
	for _, id := range ids {
		require.NoError(t, st.Create(ctx, newMachineRequest(id, prefixedData)))
	}

	rtestutils.AssertResources(ctx, t, st, ids, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})

	assert.Equal(t, []string{"ops-cp-1", "ops-cp-2", "ops-cp-3", "ops-cp-4"}, fake.InstanceNames(testProject))

	owners := map[string]string{}

	for _, id := range ids {
		var name string

		rtestutils.AssertResources(ctx, t, st, []string{id}, func(m *resources.Machine, assert *assert.Assertions) {
			name = m.TypedSpec().Value.InstanceName
			assert.NotEmpty(name)
		})

		assertNamed(ctx, t, st, fake, id, name)

		owners[name] = id
	}

	assert.Len(t, owners, len(ids), "every request has its own instance")
	assert.Greater(t, fake.Calls("CreateInstance"), len(ids), "the race made some creates fail")
}

// TestNamePrefixCollisionPicksNextNumber models another client that creates the
// chosen name between the list and the create.
func TestNamePrefixCollisionPicksNextNumber(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// err is what the losing create returns. LXD returns 409 when the name is
		// taken before the create starts, and a plain operation error when two creates
		// race inside LXD.
		err error
	}{
		{name: "conflict before the operation"},
		{name: "operation error", err: errors.New(`create instance: Instance "ops-cp-1" already exists`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fake := lxdtest.New()

			var once sync.Once

			fake.BeforeCreateInstance = func(project string, req api.InstancesPost) error {
				var err error

				once.Do(func() {
					fake.AddInstance(project, otherRequestInstance(req.Name, "ops-cp-winner"))
					err = tt.err
				})

				return err
			}

			ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

			provisionOne(ctx, t, st, testRequest)
			assertNamed(ctx, t, st, fake, testRequest, "ops-cp-2")

			winner := fake.Instance(testProject, "ops-cp-1")
			require.NotNil(t, winner)
			assert.Equal(t, "ops-cp-winner", winner.Config[configRequestID], "the winner is not adopted")
		})
	}
}

// TestNamePrefixCreateErrorWithOwnInstance models a create that LXD finished but whose
// wait failed: the instance is this request's, so it counts as created.
func TestNamePrefixCreateErrorWithOwnInstance(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()

	var once sync.Once

	fake.BeforeCreateInstance = func(project string, req api.InstancesPost) error {
		var err error

		once.Do(func() {
			inst := otherRequestInstance(req.Name, testRequest)
			inst.StatusCode = api.Stopped
			inst.Config[configUUID] = "11111111-2222-3333-4444-555555555555"
			fake.AddInstance(project, inst)

			err = errors.New("create instance: context deadline exceeded")
		})

		return err
	}

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	provisionOne(ctx, t, st, testRequest)
	assertNamed(ctx, t, st, fake, testRequest, "ops-cp-1")
	assert.Equal(t, []string{"ops-cp-1"}, fake.InstanceNames(testProject))
}

// TestNamePrefixRetryKeepsName frees a lower number while the request retries: the
// request must keep the name it stored, not take the freed number.
func TestNamePrefixRetryKeepsName(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddInstance(testProject, foreignInstance("ops-cp-1"))

	// After the create, the read of the new instance fails once, so createVM returns
	// a retry error. Meanwhile ops-cp-1 goes away.
	fake.BeforeCreateInstance = func(project string, _ api.InstancesPost) error {
		fake.RemoveInstance(project, "ops-cp-1")
		fake.FailOnce("GetInstance", api.StatusErrorf(http.StatusServiceUnavailable, "member restarting"))

		return nil
	}

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	// Wait for the first create before a later read can find the empty number.
	provisionOne(ctx, t, st, testRequest)
	assertNamed(ctx, t, st, fake, testRequest, "ops-cp-2")

	assert.Equal(t, 1, fake.Calls("CreateInstance"), "a retry must not create a second instance")
	assert.Equal(t, []string{"ops-cp-2"}, fake.InstanceNames(testProject))
}

// TestNamePrefixRetryAfterStartError checks the steps after createVM: they use the
// stored name on every retry.
func TestNamePrefixRetryAfterStartError(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddInstance(testProject, foreignInstance("ops-cp-1"))
	fake.Fail["UpdateInstanceState"] = api.StatusErrorf(http.StatusServiceUnavailable, "member restarting")

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, prefixedData)))

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONING, mrs.TypedSpec().Value.Stage)
		assert.Contains(mrs.TypedSpec().Value.Error, "member restarting")
	})

	fake.RemoveInstance(testProject, "ops-cp-1")
	fake.Clear("UpdateInstanceState")

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})

	assertNamed(ctx, t, st, fake, testRequest, "ops-cp-2")
	assert.Equal(t, 1, fake.Calls("CreateInstance"))
}

func TestNamePrefixDeprovisionAndReuse(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddInstance(testProject, foreignInstance("omni-server"))

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	ids := []string{"ops-cp-aaaaaa", "ops-cp-bbbbbb", "ops-cp-cccccc"}
	for i, id := range ids {
		provisionOne(ctx, t, st, id)
		assertNamed(ctx, t, st, fake, id, fmt.Sprintf("ops-cp-%d", i+1))
	}

	// Deprovision uses the stored name: the request ID names no instance.
	rtestutils.Destroy[*infrares.MachineRequest](ctx, t, st, []string{"ops-cp-bbbbbb"})
	rtestutils.AssertNoResource[*infrares.MachineRequestStatus](ctx, t, st, "ops-cp-bbbbbb")

	assert.Equal(t, []string{"omni-server", "ops-cp-1", "ops-cp-3"}, fake.InstanceNames(testProject))

	// The freed number goes to the next request.
	provisionOne(ctx, t, st, "ops-cp-dddddd")
	assertNamed(ctx, t, st, fake, "ops-cp-dddddd", "ops-cp-2")
}

// TestDeprovisionFindsUnnamedInstance covers a request whose create succeeded in LXD
// but whose name was never stored.
func TestDeprovisionFindsUnnamedInstance(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddInstance(testProject, otherRequestInstance("ops-cp-1", testRequest))
	fake.AddInstance(testProject, otherRequestInstance("ops-cp-2", "ops-cp-other1"))
	fake.AddInstance(testProject, foreignInstance("ops-cp-3"))

	p := newTestProvisioner(fake)

	machine := resources.NewMachine(infra.ResourceNamespace(meta.ProviderID), testRequest)
	machine.TypedSpec().Value.Project = testProject

	require.NoError(t, p.Deprovision(t.Context(), zaptest.NewLogger(t), machine, infrares.NewMachineRequest(testRequest)))
	assert.Equal(t, []string{"ops-cp-2", "ops-cp-3"}, fake.InstanceNames(testProject))

	// Nothing of this request is left: Deprovision deletes nothing more.
	require.NoError(t, p.Deprovision(t.Context(), zaptest.NewLogger(t), machine, infrares.NewMachineRequest(testRequest)))
	assert.Equal(t, 1, fake.Calls("DeleteInstance"))
}

func TestChooseNameAdoptsOwnInstance(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddInstance(testProject, foreignInstance("ops-cp-1"))
	fake.AddInstance(testProject, otherRequestInstance("ops-cp-7", testRequest))

	p := newTestProvisioner(fake)
	markers := instanceMarkers{ProviderID: meta.ProviderID, RequestID: testRequest}

	name, err := p.chooseName(t.Context(), testProject, "ops-cp", markers)
	require.NoError(t, err)
	assert.Equal(t, "ops-cp-7", name)

	name, err = p.chooseName(t.Context(), testProject, "", markers)
	require.NoError(t, err)
	assert.Equal(t, testRequest, name, "without a prefix the name is the request ID")
}
