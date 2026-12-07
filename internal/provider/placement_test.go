package provider

import (
	"context"
	"testing"
	"time"

	"github.com/canonical/lxd/shared/api"
	"github.com/cosi-project/runtime/pkg/resource/rtestutils"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	infrares "github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/lxd/lxdtest"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider/resources"
)

const (
	gib = int64(1) << 30

	testReserve = 16 * gib
	// providerData asks for 12288 MiB.
	testRequestMemory = 12 * gib
)

// vm returns an instance whose expanded config has limit as limits.memory, or no
// limit when limit is empty.
func vm(project, name, location string, status api.StatusCode, limit string) api.Instance {
	expanded := map[string]string{"volatile.uuid": name}
	if limit != "" {
		expanded[configLimitsMemory] = limit
	}

	return api.Instance{
		Name:           name,
		Project:        project,
		Location:       location,
		StatusCode:     status,
		Config:         map[string]string{},
		ExpandedConfig: expanded,
	}
}

func TestPlanPlacement(t *testing.T) {
	t.Parallel()

	three := []memberMemory{{"m1", 64 * gib}, {"m2", 64 * gib}, {"m3", 64 * gib}}

	for _, tc := range []struct {
		name      string
		members   []memberMemory
		instances []api.Instance
		want      string
		wantFree  map[string]int64
		defaulted []string
		unknown   []string
	}{
		{
			name:    "most free budget wins",
			members: three,
			instances: []api.Instance{
				vm("ops", "a", "m1", api.Running, "30GiB"),
				vm("ops", "b", "m2", api.Running, "10GiB"),
				vm("ops", "c", "m3", api.Running, "20GiB"),
			},
			want:     "m2",
			wantFree: map[string]int64{"m1": 18 * gib, "m2": 38 * gib, "m3": 28 * gib},
		},
		{
			name:    "stopped instances and other projects count",
			members: three,
			instances: []api.Instance{
				vm("ops", "a", "m1", api.Stopped, "40GiB"),
				vm("prod", "b", "m2", api.Running, "40GiB"),
				vm("ops", "c", "m3", api.Running, "30GiB"),
			},
			want:     "m3",
			wantFree: map[string]int64{"m1": 8 * gib, "m2": 8 * gib, "m3": 18 * gib},
		},
		{
			name:    "no limit counts as 1GiB",
			members: three[:2],
			instances: []api.Instance{
				vm("ops", "a", "m1", api.Running, "30GiB"),
				vm("ops", "no-limit", "m1", api.Stopped, ""),
				vm("ops", "b", "m2", api.Running, "30GiB"),
			},
			want:      "m2",
			wantFree:  map[string]int64{"m1": 17 * gib, "m2": 18 * gib},
			defaulted: []string{"ops/no-limit"},
		},
		{
			name:    "the expanded config is read, not the local config",
			members: three[:2],
			instances: []api.Instance{
				{Name: "profile", Project: "ops", Location: "m1", Config: map[string]string{}, ExpandedConfig: map[string]string{configLimitsMemory: "40GiB"}},
				vm("ops", "b", "m2", api.Running, "30GiB"),
			},
			want:     "m2",
			wantFree: map[string]int64{"m1": 8 * gib, "m2": 18 * gib},
		},
		{
			name:    "units and percentages parse as LXD parses them",
			members: three[:2],
			instances: []api.Instance{
				vm("ops", "a", "m1", api.Running, "50%"),
				vm("ops", "b", "m2", api.Running, "20000MiB"),
				vm("ops", "c", "m2", api.Running, "1000000000"),
			},
			want: "m2",
			// LXD divides before it multiplies, so 50% is a little less than 32GiB.
			wantFree: map[string]int64{"m1": 48*gib - 64*gib/100*50, "m2": 48*gib - 20000*mib - 1_000_000_000},
		},
		{
			name:      "an exact fit is room",
			members:   []memberMemory{{"m1", 28 * gib}},
			want:      "m1",
			wantFree:  map[string]int64{"m1": 12 * gib},
			instances: nil,
		},
		{
			name:    "no member has room",
			members: three[:2],
			instances: []api.Instance{
				vm("ops", "a", "m1", api.Running, "37GiB"),
				vm("ops", "b", "m2", api.Running, "40GiB"),
			},
			want:     "",
			wantFree: map[string]int64{"m1": 11 * gib, "m2": 8 * gib},
		},
		{
			name:    "instances on other members do not count",
			members: three[:1],
			instances: []api.Instance{
				vm("ops", "a", "offline", api.Running, "60GiB"),
			},
			want:     "m1",
			wantFree: map[string]int64{"m1": 48 * gib},
		},
		{
			name:    "a member with an unreadable instance is never chosen",
			members: three[:2],
			instances: []api.Instance{
				{Name: "lost", Project: "ops", Location: "m1", StatusCode: api.Error},
				vm("ops", "bad", "m2", api.Running, "lots"),
			},
			want:    "",
			unknown: []string{"m1", "m2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plan := planPlacement(tc.members, tc.instances, testReserve, testRequestMemory)

			assert.Equal(t, tc.want, plan.Member)
			assert.Equal(t, tc.defaulted, plan.Defaulted)

			var unknown []string

			for _, b := range plan.Budgets {
				if b.Unknown != "" {
					unknown = append(unknown, b.Name)

					continue
				}

				if want, ok := tc.wantFree[b.Name]; ok {
					assert.Equal(t, want, b.Free, "free budget of %s", b.Name)
				}
			}

			assert.Equal(t, tc.unknown, unknown)
		})
	}
}

func TestAutoCandidates(t *testing.T) {
	t.Parallel()

	members := []api.ClusterMember{
		{ServerName: "m3", Status: "Online", Groups: []string{"default", "fast"}},
		{ServerName: "m1", Status: "Online", Groups: []string{"default"}},
		{ServerName: "evacuated", Status: "Evacuated", Groups: []string{"default", "fast"}},
		{ServerName: "offline", Status: "Offline", Groups: []string{"default", "fast"}},
		{ServerName: "manual", Status: "Online", Groups: []string{"default", "fast"}, Config: map[string]string{schedulerConfigKey: "manual"}},
		{ServerName: "group-only", Status: "Online", Groups: []string{"fast"}, Config: map[string]string{schedulerConfigKey: "group"}},
	}

	assert.Equal(t, []string{"m1", "m3"}, autoCandidates(members, ""))
	assert.Equal(t, []string{"group-only", "m3"}, autoCandidates(members, "@fast"))
	assert.Empty(t, autoCandidates(members, "@none"))
}

// newReserveProvisioner returns a test provisioner with the 16GiB reserve and three
// 64GiB members.
func newReserveProvisioner(fake *lxdtest.Fake) *Provisioner {
	for _, name := range []string{"member-1", "member-2", "member-3"} {
		fake.AddMember(api.ClusterMember{ServerName: name, Groups: []string{"default"}}, uint64(64*gib))
	}

	p := newTestProvisioner(fake)
	p.memoryReserve = testReserve

	return p
}

// assertLocation waits until the request is provisioned and checks its member.
func assertLocation(ctx context.Context, t *testing.T, st state.State, fake *lxdtest.Fake, id, member string) {
	t.Helper()

	rtestutils.AssertResources(ctx, t, st, []string{id}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})

	rtestutils.AssertResources(ctx, t, st, []string{id}, func(m *resources.Machine, assert *assert.Assertions) {
		assert.Equal(member, m.TypedSpec().Value.Location)
	})

	inst := fake.Instance(testProject, id)
	require.NotNil(t, inst)
	assert.Equal(t, member, inst.Location)
}

// assertRefused waits until Omni shows the retry error, and checks that no create ran.
func assertRefused(ctx context.Context, t *testing.T, st state.State, fake *lxdtest.Fake, id, message string) {
	t.Helper()

	rtestutils.AssertResources(ctx, t, st, []string{id}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONING, mrs.TypedSpec().Value.Stage)
		assert.Contains(mrs.TypedSpec().Value.Error, message)
	})

	assert.Zero(t, fake.Calls("CreateInstance"))
}

func TestPlacementChoosesMostFreeMember(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newReserveProvisioner(fake)

	// LXD's own choice would be member-1, the fake's DefaultLocation.
	fake.AddInstance("ops", vm("ops", "a", "member-1", api.Running, "28GiB"))
	fake.AddInstance("ops", vm("ops", "b", "member-2", api.Running, "8GiB"))
	fake.AddInstance("ops", vm("ops", "c", "member-3", api.Running, "18GiB"))

	ctx, st := setupOmni(t, p, &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))
	assertLocation(ctx, t, st, fake, testRequest, "member-2")
}

func TestPlacementCountsStoppedAndOtherProjects(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newReserveProvisioner(fake)

	fake.AddInstance("ops", vm("ops", "stopped", "member-1", api.Stopped, "40GiB"))
	fake.AddInstance("prod", vm("prod", "other-project", "member-3", api.Running, "40GiB"))
	fake.AddInstance("ops", vm("ops", "running", "member-2", api.Running, "30GiB"))

	ctx, st := setupOmni(t, p, &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))
	assertLocation(ctx, t, st, fake, testRequest, "member-2")
}

func TestPlacementCountsMissingLimitAsDefault(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newReserveProvisioner(fake)

	// Without the 1GiB default, member-1 ties with member-2 and wins by name.
	fake.AddInstance("ops", vm("ops", "a", "member-1", api.Running, "30GiB"))
	fake.AddInstance("ops", vm("ops", "no-limit", "member-1", api.Stopped, ""))
	fake.AddInstance("ops", vm("ops", "b", "member-2", api.Running, "30GiB"))
	fake.AddInstance("ops", vm("ops", "c", "member-3", api.Running, "40GiB"))

	ctx, st := setupOmni(t, p, &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))
	assertLocation(ctx, t, st, fake, testRequest, "member-2")
}

func TestPlacementRetriesWhenNoMemberHasRoom(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newReserveProvisioner(fake)

	for _, member := range []string{"member-1", "member-2", "member-3"} {
		fake.AddInstance("ops", vm("ops", "big-"+member, member, api.Running, "40GiB"))
	}

	ctx, st := setupOmni(t, p, &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))
	assertRefused(ctx, t, st, fake, testRequest, "no cluster member has room for 12.0GiB with a 16.0GiB memory reserve")

	// The step runs again and uses the member that now has room.
	fake.RemoveInstance("ops", "big-member-3")
	assertLocation(ctx, t, st, fake, testRequest, "member-3")
}

func TestPlacementExplicitTarget(t *testing.T) {
	t.Parallel()

	t.Run("refused without room", func(t *testing.T) {
		t.Parallel()

		fake := lxdtest.New()
		p := newReserveProvisioner(fake)

		fake.AddInstance("ops", vm("ops", "big", "member-2", api.Running, "40GiB"))

		ctx, st := setupOmni(t, p, &recordingResolver{})

		require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData+"target: member-2\n")))
		assertRefused(ctx, t, st, fake, testRequest, "target member member-2 has no room for 12.0GiB with a 16.0GiB memory reserve (member-2: 8.0GiB free")
	})

	t.Run("kept with room", func(t *testing.T) {
		t.Parallel()

		fake := lxdtest.New()
		p := newReserveProvisioner(fake)

		// member-3 has room but less than member-1; the target must still win.
		fake.AddInstance("ops", vm("ops", "some", "member-3", api.Running, "30GiB"))

		ctx, st := setupOmni(t, p, &recordingResolver{})

		require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData+"target: member-3\n")))
		assertLocation(ctx, t, st, fake, testRequest, "member-3")
		assert.Zero(t, fake.Calls("ListClusterMembers"), "a member target needs no member list")
	})
}

func TestPlacementWithoutReserve(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newReserveProvisioner(fake)
	p.memoryReserve = 0

	// Every member is full, which a reserve would refuse.
	for _, member := range []string{"member-1", "member-2", "member-3"} {
		fake.AddInstance("ops", vm("ops", "big-"+member, member, api.Running, "60GiB"))
	}

	ctx, st := setupOmni(t, p, &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData+"target: member-2\n")))
	assertLocation(ctx, t, st, fake, testRequest, "member-2")

	require.NoError(t, st.Create(ctx, newMachineRequest("ops-workers-def456", providerData)))
	assertLocation(ctx, t, st, fake, "ops-workers-def456", lxdtest.DefaultLocation)

	for _, method := range []string{"ListClusterMembers", "GetMemberResources", "ListAllInstances"} {
		assert.Zero(t, fake.Calls(method), method)
	}
}

func TestPlacementSerializesConcurrentRequests(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newReserveProvisioner(fake)

	// Each member has room for one 12GiB VM: 64 - 16 - 36 = 12.
	for _, member := range []string{"member-1", "member-2", "member-3"} {
		fake.AddInstance("ops", vm("ops", "big-"+member, member, api.Running, "36GiB"))
	}

	// A slow create keeps a racing request inside its own placement meanwhile.
	fake.BeforeCreateInstance = func(string, api.InstancesPost) error {
		time.Sleep(200 * time.Millisecond)

		return nil
	}

	ctx, st := setupOmni(t, p, &recordingResolver{})

	ids := []string{"ops-workers-aaaaaa", "ops-workers-bbbbbb", "ops-workers-cccccc"}
	for _, id := range ids {
		require.NoError(t, st.Create(ctx, newMachineRequest(id, providerData)))
	}

	rtestutils.AssertResources(ctx, t, st, ids, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})

	locations := map[string]string{}

	for _, id := range ids {
		inst := fake.Instance(testProject, id)
		require.NotNil(t, inst)

		other, taken := locations[inst.Location]
		assert.False(t, taken, "%s and %s share %s", id, other, inst.Location)

		locations[inst.Location] = id
	}
}
