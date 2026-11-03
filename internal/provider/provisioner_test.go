package provider

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/canonical/lxd/shared/api"
	"github.com/cosi-project/runtime/pkg/resource/rtestutils"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	"github.com/cosi-project/runtime/pkg/state/registry"
	"github.com/siderolabs/image-factory/pkg/schematic"
	"github.com/siderolabs/omni/client/api/omni/specs"
	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	infrares "github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	resourceregistry "github.com/siderolabs/omni/client/pkg/omni/resources/registry"
	"github.com/siderolabs/omni/client/pkg/omni/resources/siderolink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"golang.org/x/sync/errgroup"

	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/lxd/lxdtest"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider/meta"
	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/provider/resources"
)

const (
	testProject  = "ops"
	testRequest  = "ops-workers-abc123"
	providerData = `project: ops
cpu: 3
memory: 12288
disk_size: 30
network: ops-ovn
`
)

var fastIntervals = intervals{
	retry:      50 * time.Millisecond,
	importPoll: 20 * time.Millisecond,
	startPoll:  20 * time.Millisecond,
	uuidPoll:   20 * time.Millisecond,
}

func newTestProvisioner(fake *lxdtest.Fake) *Provisioner {
	p := newProvisioner(fake, meta.ProviderID, []string{testProject}, func(context.Context, imagefactory.InstallationMedia) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("qcow2")), nil
	})
	p.intervals = fastIntervals

	return p
}

// recordingResolver stands in for Omni's installation media API and keeps the
// schematics it was asked for.
type recordingResolver struct {
	schematics []schematic.Schematic
	mu         sync.Mutex
}

func (r *recordingResolver) resolve(_ context.Context, _ string, s schematic.Schematic, spec provision.MediaSpec) (imagefactory.InstallationMedia, error) {
	r.mu.Lock()
	r.schematics = append(r.schematics, s)
	r.mu.Unlock()

	id, err := s.ID()
	if err != nil {
		return imagefactory.InstallationMedia{}, err
	}

	return imagefactory.InstallationMedia{
		SchematicID:      id,
		URL:              "https://factory.test/image/" + id + "/" + spec.Format,
		ImageFactoryHost: "factory.test",
	}, nil
}

func (r *recordingResolver) last() schematic.Schematic {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.schematics[len(r.schematics)-1]
}

// setupOmni runs the provider against an in-memory Omni state, as Omni's own infra
// tests do, so the real provision controller drives the steps.
func setupOmni(t *testing.T, p *Provisioner, resolver *recordingResolver) (context.Context, state.State) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)

	st := state.WrapCore(namespaced.NewState(inmem.Build))

	reg := registry.NewResourceRegistry(st)
	require.NoError(t, reg.RegisterDefault(ctx))

	for _, r := range resourceregistry.Resources {
		require.NoError(t, reg.Register(ctx, r))
	}

	provider, err := infra.NewProvider(meta.ProviderID, p, infra.ProviderConfig{Name: "LXD", Schema: Schema})
	require.NoError(t, err)

	eg, egCtx := errgroup.WithContext(ctx)

	eg.Go(func() error {
		// The same concurrency as the --concurrency default, so requests race as they do
		// in production.
		return provider.Run(egCtx, zaptest.NewLogger(t), infra.WithState(st), infra.WithInstallationMediaResolver(resolver.resolve),
			infra.WithConcurrency(4))
	})

	t.Cleanup(func() {
		cancel()
		require.NoError(t, eg.Wait())
	})

	joinConfig := siderolink.NewProviderJoinConfig(meta.ProviderID)
	joinConfig.TypedSpec().Value.JoinToken = "join-token"
	joinConfig.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)
	require.NoError(t, st.Create(ctx, joinConfig))

	apiConfig := siderolink.NewAPIConfig()
	apiConfig.TypedSpec().Value.MachineApiAdvertisedUrl = "grpc://10.160.238.251:8090"
	apiConfig.TypedSpec().Value.EventsPort = 8091
	apiConfig.TypedSpec().Value.LogsPort = 8092
	require.NoError(t, st.Create(ctx, apiConfig))

	return ctx, st
}

func newMachineRequest(id, data string) *infrares.MachineRequest {
	req := infrares.NewMachineRequest(id)
	req.Metadata().Labels().Set(omni.LabelInfraProviderID, meta.ProviderID)
	req.Metadata().Labels().Set(omni.LabelMachineRequestSet, "ops-workers")
	req.TypedSpec().Value.TalosVersion = "v1.14.5"
	req.TypedSpec().Value.ProviderData = data

	return req
}

func TestProvisionAndDeprovision(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	// omni-server shares the project; the provider must never touch it.
	fake.AddInstance(testProject, api.Instance{Name: "omni-server", StatusCode: api.Running})

	resolver := &recordingResolver{}
	ctx, st := setupOmni(t, newTestProvisioner(fake), resolver)

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))

	var machineUUID string

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
		assert.NotEmpty(mrs.TypedSpec().Value.Id)

		machineUUID = mrs.TypedSpec().Value.Id
	})

	inst := fake.Instance(testProject, testRequest)
	require.NotNil(t, inst)
	assert.Equal(t, api.Running, inst.StatusCode)
	assert.Equal(t, machineUUID, inst.Config[configUUID], "Omni's machine ID is the SMBIOS UUID")
	assert.Equal(t, "12288MiB", inst.Config["limits.memory"])
	assert.Equal(t, "ops-workers", inst.Config[configRequestSet])

	// The join parameters are in the image, because the VM has no cidata disk.
	assert.True(t, slices.ContainsFunc(resolver.last().Customization.ExtraKernelArgs, func(arg string) bool {
		return strings.HasPrefix(arg, "siderolink.api=")
	}), "kernel args: %v", resolver.last().Customization.ExtraKernelArgs)

	rtestutils.AssertResources(ctx, t, st, []string{hostnamePatchID(testRequest)}, func(r *infrares.ConfigPatchRequest, assert *assert.Assertions) {
		data, err := r.TypedSpec().Value.GetUncompressedData()
		assert.NoError(err)
		assert.Contains(string(data.Data()), "hostname: "+testRequest)
	})

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(m *resources.Machine, assert *assert.Assertions) {
		spec := m.TypedSpec().Value
		assert.Equal(testProject, spec.Project)
		assert.Equal(testRequest, spec.InstanceName)
		assert.Equal(machineUUID, spec.Uuid)
		assert.Equal(lxdtest.DefaultLocation, spec.Location)
		assert.True(strings.HasPrefix(spec.ImageAlias, "talos-1.14.5-"), spec.ImageAlias)
		assert.Equal(inst.Config[configBaseImage], spec.ImageFingerprint)
	})

	rtestutils.Destroy[*infrares.MachineRequest](ctx, t, st, []string{testRequest})
	rtestutils.AssertNoResource[*infrares.MachineRequestStatus](ctx, t, st, testRequest)

	assert.Nil(t, fake.Instance(testProject, testRequest))
	assert.NotNil(t, fake.Instance(testProject, "omni-server"))

	images, err := fake.ListImages(ctx, testProject)
	require.NoError(t, err)
	assert.Len(t, images, 1, "a new image is kept for the next request")
}

func TestProvisionSharesOneImage(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	ids := []string{"ops-workers-aaaaaa", "ops-workers-bbbbbb", "ops-workers-cccccc"}

	for _, id := range ids {
		require.NoError(t, st.Create(ctx, newMachineRequest(id, providerData)))
	}

	rtestutils.AssertResources(ctx, t, st, ids, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})

	assert.Equal(t, 1, fake.Calls("UploadImage"))
}

func TestProvisionRejectsInvalidData(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, "project: prod\ncpu: 2\nmemory: 4096\ndisk_size: 20\n")))

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_FAILED, mrs.TypedSpec().Value.Stage)
		assert.Contains(mrs.TypedSpec().Value.Error, `project "prod" is not in`)
	})

	assert.Zero(t, fake.Calls("CreateInstance"))
}

func TestProvisionRefusesForeignInstance(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddInstance(testProject, api.Instance{Name: testRequest, StatusCode: api.Running})

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_FAILED, mrs.TypedSpec().Value.Stage)
		assert.Contains(mrs.TypedSpec().Value.Error, "was not created for this machine request")
	})

	// Teardown must leave the foreign instance alone.
	rtestutils.Destroy[*infrares.MachineRequest](ctx, t, st, []string{testRequest})
	assert.NotNil(t, fake.Instance(testProject, testRequest))
	assert.Zero(t, fake.Calls("DeleteInstance"))
}

func TestProvisionRetriesTransientLXDError(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.Fail["UpdateInstanceState"] = api.StatusErrorf(http.StatusServiceUnavailable, "member restarting")

	ctx, st := setupOmni(t, newTestProvisioner(fake), &recordingResolver{})

	require.NoError(t, st.Create(ctx, newMachineRequest(testRequest, providerData)))

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONING, mrs.TypedSpec().Value.Stage)
		assert.Contains(mrs.TypedSpec().Value.Error, "member restarting")
	})

	fake.Clear("UpdateInstanceState")

	rtestutils.AssertResources(ctx, t, st, []string{testRequest}, func(mrs *infrares.MachineRequestStatus, assert *assert.Assertions) {
		assert.Equal(specs.MachineRequestStatusSpec_PROVISIONED, mrs.TypedSpec().Value.Stage)
	})

	assert.Equal(t, 1, fake.Calls("CreateInstance"), "a retry must not create a second instance")
}

func TestCleanupImages(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	old := now.Add(-2 * time.Hour)

	fake := lxdtest.New()
	marked := map[string]string{imagePropProviderID: meta.ProviderID}

	fake.AddImage(testProject, api.Image{Fingerprint: "unused-old", UploadedAt: old, Properties: marked}, "talos-1.14.4-aaaaaaaa")
	fake.AddImage(testProject, api.Image{Fingerprint: "unused-new", UploadedAt: now.Add(-time.Minute), Properties: marked}, "")
	fake.AddImage(testProject, api.Image{Fingerprint: "used-old", UploadedAt: old, Properties: marked}, "")
	fake.AddImage(testProject, api.Image{Fingerprint: "other-provider", UploadedAt: old, Properties: map[string]string{imagePropProviderID: "lxd-prod"}}, "")
	fake.AddImage(testProject, api.Image{Fingerprint: "nixos", UploadedAt: old}, "nixos-25.11")

	fake.AddInstance(testProject, api.Instance{Name: "node", Config: map[string]string{configBaseImage: "used-old"}})

	p := newTestProvisioner(fake)
	p.now = func() time.Time { return now }

	require.NoError(t, p.cleanupImages(t.Context(), zaptest.NewLogger(t), testProject))

	images, err := fake.ListImages(t.Context(), testProject)
	require.NoError(t, err)

	var left []string
	for _, img := range images {
		left = append(left, img.Fingerprint)
	}

	assert.ElementsMatch(t, []string{"unused-new", "used-old", "other-provider", "nixos"}, left)

	_, err = fake.GetImageAlias(t.Context(), testProject, "talos-1.14.4-aaaaaaaa")
	assert.Error(t, err, "the alias goes with its image")
}

func TestCleanupImagesAbortsWhenAProjectIsUnreadable(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.AddImage(testProject, api.Image{
		Fingerprint: "old",
		UploadedAt:  time.Unix(0, 0),
		Properties:  map[string]string{imagePropProviderID: meta.ProviderID},
	}, "")
	fake.Fail["ListInstances"] = api.StatusErrorf(http.StatusForbidden, "User does not have permission for project")

	p := newTestProvisioner(fake)

	err := p.cleanupImages(t.Context(), zaptest.NewLogger(t), testProject)
	require.Error(t, err)
	assert.NotNil(t, fake.Image(testProject, "old"))
}

func TestDeprovisionWithoutState(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	p := newTestProvisioner(fake)

	machine := resources.NewMachine(infra.ResourceNamespace(meta.ProviderID), testRequest)

	require.NoError(t, p.Deprovision(t.Context(), zaptest.NewLogger(t), machine, infrares.NewMachineRequest(testRequest)))
	assert.Zero(t, fake.Calls("GetInstance"))
}

func TestNewProvisionerValidates(t *testing.T) {
	t.Parallel()

	_, err := NewProvisioner(lxdtest.New(), Options{AllowedProjects: []string{"ops"}})
	assert.ErrorContains(t, err, "provider ID")

	_, err = NewProvisioner(lxdtest.New(), Options{ProviderID: "lxd"})
	assert.ErrorContains(t, err, "allowed LXD project")
}
