package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/canonical/lxd/shared/api"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"go.uber.org/zap"

	"github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/lxd"
	"github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/provider/resources"
)

const (
	// A media or LXD error here is usually transient (factory build, member restart);
	// a retry error keeps the request in PROVISIONING with the error shown in Omni.
	transientRetryInterval = 30 * time.Second
	startPollInterval      = 5 * time.Second
	uuidPollInterval       = 2 * time.Second

	// An image younger than this is kept even when no instance uses it, so cleanup
	// cannot remove an image that a request has just imported but not yet used.
	defaultImageMinAge = time.Hour

	configBaseImage = "volatile.base_image"
	configUUID      = "volatile.uuid"
)

// Options configures a Provisioner.
type Options struct {
	ProviderID string
	// AllowedProjects are the LXD projects machine classes may use. Image cleanup also
	// reads instances from all of them, because projects with features.images off
	// share the default project's images.
	AllowedProjects []string
	// HTTPClient downloads installation media. nil means http.DefaultClient.
	HTTPClient *http.Client
}

// Provisioner creates Talos VMs in LXD for Omni machine requests.
type Provisioner struct {
	lxd             lxd.Client
	importer        *importer
	now             func() time.Time
	providerID      string
	allowedProjects []string
	imageMinAge     time.Duration
	intervals       intervals

	// imageMu stops image cleanup from deleting an image between the alias lookup and
	// the instance create that uses it. Creates share it, cleanup takes it alone.
	imageMu sync.RWMutex
}

// NewProvisioner returns a Provisioner that uses client for all LXD calls.
func NewProvisioner(client lxd.Client, opts Options) (*Provisioner, error) {
	if opts.ProviderID == "" {
		return nil, errors.New("provider ID is required")
	}

	if len(opts.AllowedProjects) == 0 {
		return nil, errors.New("at least one allowed LXD project is required")
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	return newProvisioner(client, opts.ProviderID, opts.AllowedProjects, httpFetch(httpClient)), nil
}

func newProvisioner(client lxd.Client, providerID string, allowedProjects []string, fetch fetchFunc) *Provisioner {
	return &Provisioner{
		lxd:             client,
		importer:        newImporter(client, fetch, providerID),
		now:             time.Now,
		providerID:      providerID,
		allowedProjects: slices.Clone(allowedProjects),
		imageMinAge:     defaultImageMinAge,
		intervals:       defaultIntervals,
	}
}

// intervals are the requeue delays; tests shorten them.
type intervals struct {
	retry, importPoll, startPoll, uuidPoll time.Duration
}

var defaultIntervals = intervals{
	retry:      transientRetryInterval,
	importPoll: importPollInterval,
	startPoll:  startPollInterval,
	uuidPoll:   uuidPollInterval,
}

type pctx = provision.Context[*resources.Machine]

// ProvisionSteps implements provision.Provisioner.
//
// After a retry the controller resumes at the step it ran last, so each step must be
// safe to run again and must not depend on work an earlier step did in memory.
func (p *Provisioner) ProvisionSteps() []provision.Step[*resources.Machine] {
	return []provision.Step[*resources.Machine]{
		provision.NewStep("validateRequest", p.validateRequest),
		provision.NewStep("ensureImage", p.ensureImage),
		provision.NewStep("createVM", p.createVM),
		provision.NewStep("mapUUID", p.mapUUID),
		provision.NewStep("hostnamePatch", p.hostnamePatch),
		provision.NewStep("startVM", p.startVM),
	}
}

// providerData reads, defaults and validates the machine-class data.
func (p *Provisioner) providerData(pc pctx) (Data, error) {
	var data Data

	if err := pc.UnmarshalProviderData(&data); err != nil {
		return Data{}, fmt.Errorf("parse provider data: %w", err)
	}

	data = data.withDefaults()

	if err := data.validate(p.allowedProjects); err != nil {
		return Data{}, fmt.Errorf("invalid provider data: %w", err)
	}

	return data, nil
}

func (p *Provisioner) markers(pc pctx) instanceMarkers {
	set, _ := pc.GetMachineRequestSetID()

	return instanceMarkers{
		ProviderID: p.providerID,
		RequestID:  pc.GetRequestID(),
		RequestSet: set,
	}
}

// validateRequest records where the instance will live. Deprovision reads only the
// state, so the project must be stored before anything exists in LXD.
func (p *Provisioner) validateRequest(_ context.Context, _ *zap.Logger, pc pctx) error {
	data, err := p.providerData(pc)
	if err != nil {
		return err
	}

	name, err := instanceName(pc.GetRequestID())
	if err != nil {
		return err
	}

	spec := pc.State.TypedSpec().Value
	spec.Project = data.Project
	spec.InstanceName = name
	spec.TalosVersion = pc.GetTalosVersion()

	return nil
}

// ensureImage waits until the request's image exists in LXD. It is a separate step
// from createVM so that Omni shows the long download as its own stage.
func (p *Provisioner) ensureImage(ctx context.Context, logger *zap.Logger, pc pctx) error {
	_, err := p.resolveImage(ctx, logger, pc)

	return err
}

// resolveImage returns the fingerprint of the request's image. It returns a retry
// error while the image imports, so callers return its error unchanged.
func (p *Provisioner) resolveImage(ctx context.Context, logger *zap.Logger, pc pctx) (string, error) {
	spec := pc.State.TypedSpec().Value

	media, err := pc.EnsureInstallationMedia(ctx, logger, mediaSpec())
	if err != nil {
		return "", provision.NewRetryErrorf(p.intervals.retry, "resolve installation media: %w", err)
	}

	alias := imageAlias(pc.GetTalosVersion(), media.SchematicID)

	spec.Schematic = media.SchematicID
	spec.ImageAlias = alias

	fingerprint, ready, err := p.importer.ensure(ctx, logger, imageRequest{
		Media:        media,
		Project:      spec.Project,
		Alias:        alias,
		TalosVersion: pc.GetTalosVersion(),
	})
	if err != nil {
		return "", provision.NewRetryErrorf(p.intervals.retry, "import image %s: %w", alias, err)
	}

	if !ready {
		return "", provision.NewRetryInterval(p.intervals.importPoll)
	}

	spec.ImageFingerprint = fingerprint

	return fingerprint, nil
}

// createVM creates the stopped instance, or adopts it after a retry.
func (p *Provisioner) createVM(ctx context.Context, logger *zap.Logger, pc pctx) error {
	spec := pc.State.TypedSpec().Value
	markers := p.markers(pc)

	inst, err := p.ownedInstance(ctx, spec.Project, spec.InstanceName, markers)
	if err != nil {
		return err
	}

	if inst == nil {
		if err = p.createInstance(ctx, logger, pc, markers); err != nil {
			return err
		}

		if inst, err = p.lxd.GetInstance(ctx, spec.Project, spec.InstanceName); err != nil {
			return fmt.Errorf("read instance %s: %w", spec.InstanceName, err)
		}
	}

	spec.Location = inst.Location

	return nil
}

func (p *Provisioner) createInstance(ctx context.Context, logger *zap.Logger, pc pctx, markers instanceMarkers) error {
	data, err := p.providerData(pc)
	if err != nil {
		return err
	}

	spec := pc.State.TypedSpec().Value

	p.imageMu.RLock()
	defer p.imageMu.RUnlock()

	// Resolved again under the lock: cleanup may have removed the image since
	// ensureImage ran, and then this imports it again.
	fingerprint, err := p.resolveImage(ctx, logger, pc)
	if err != nil {
		return err
	}

	req := instanceRequest(data, spec.InstanceName, fingerprint, markers)

	if err = p.lxd.CreateInstance(ctx, spec.Project, data.Target, req); err != nil {
		return fmt.Errorf("create instance %s in project %s: %w", spec.InstanceName, spec.Project, err)
	}

	logger.Info("created instance",
		zap.String("instance", spec.InstanceName),
		zap.String("project", spec.Project),
		zap.String("image", spec.ImageAlias),
	)

	return nil
}

// ownedInstance returns the instance if it exists and belongs to this request, nil if
// it does not exist, and an error if another owner holds the name.
func (p *Provisioner) ownedInstance(ctx context.Context, project, name string, markers instanceMarkers) (*api.Instance, error) {
	inst, err := p.lxd.GetInstance(ctx, project, name)
	if lxd.IsNotFound(err) {
		return nil, nil //nolint:nilnil
	}

	if err != nil {
		return nil, fmt.Errorf("read instance %s: %w", name, err)
	}

	if !ownedBy(inst, markers) {
		return nil, fmt.Errorf("instance %s already exists in project %s and was not created for this machine request; delete or rename it", name, project)
	}

	return inst, nil
}

// mapUUID tells Omni which machine will join for this request. The join token does
// not carry the request ID, so this link must exist before the VM boots.
func (p *Provisioner) mapUUID(ctx context.Context, _ *zap.Logger, pc pctx) error {
	spec := pc.State.TypedSpec().Value

	inst, err := p.ownedInstance(ctx, spec.Project, spec.InstanceName, p.markers(pc))
	if err != nil {
		return err
	}

	if inst == nil {
		return fmt.Errorf("instance %s disappeared before its UUID was read", spec.InstanceName)
	}

	id := inst.Config[configUUID]
	if id == "" {
		return provision.NewRetryInterval(p.intervals.uuidPoll)
	}

	spec.Uuid = id

	pc.SetMachineUUID(id)
	pc.SetMachineInfraID(spec.InstanceName)

	return nil
}

func (p *Provisioner) hostnamePatch(ctx context.Context, _ *zap.Logger, pc pctx) error {
	data, err := hostnamePatch(pc.State.TypedSpec().Value.InstanceName)
	if err != nil {
		return err
	}

	if err = pc.CreateConfigPatch(ctx, hostnamePatchID(pc.GetRequestID()), data); err != nil {
		return fmt.Errorf("create hostname patch: %w", err)
	}

	return nil
}

// startVM starts the instance and finishes only once LXD reports it running, polling
// instead of blocking the controller.
func (p *Provisioner) startVM(ctx context.Context, logger *zap.Logger, pc pctx) error {
	spec := pc.State.TypedSpec().Value

	inst, err := p.ownedInstance(ctx, spec.Project, spec.InstanceName, p.markers(pc))
	if err != nil {
		return err
	}

	if inst == nil {
		return fmt.Errorf("instance %s disappeared before it started", spec.InstanceName)
	}

	if inst.StatusCode == api.Running {
		return nil
	}

	if err = p.lxd.UpdateInstanceState(ctx, spec.Project, spec.InstanceName, api.InstanceStatePut{Action: "start"}); err != nil {
		return provision.NewRetryErrorf(p.intervals.retry, "start instance %s: %w", spec.InstanceName, err)
	}

	logger.Info("started instance", zap.String("instance", spec.InstanceName))

	return provision.NewRetryInterval(p.intervals.startPoll)
}

// Deprovision implements provision.Provisioner. It deletes only an instance that
// carries this request's markers.
func (p *Provisioner) Deprovision(ctx context.Context, logger *zap.Logger, machine *resources.Machine, request *infra.MachineRequest) error {
	spec := machine.TypedSpec().Value

	// validateRequest never completed, so nothing was created.
	if spec.Project == "" || spec.InstanceName == "" {
		return nil
	}

	markers := instanceMarkers{ProviderID: p.providerID, RequestID: request.Metadata().ID()}
	logger = logger.With(zap.String("instance", spec.InstanceName), zap.String("project", spec.Project))

	inst, err := p.lxd.GetInstance(ctx, spec.Project, spec.InstanceName)

	switch {
	case lxd.IsNotFound(err):
		logger.Info("instance already gone")
	case err != nil:
		return fmt.Errorf("read instance %s: %w", spec.InstanceName, err)
	case !ownedBy(inst, markers):
		// Never delete what this request did not create; the request can still finish.
		logger.Warn("instance is not owned by this machine request, leaving it in place")
	default:
		if err = p.lxd.DeleteInstance(ctx, spec.Project, spec.InstanceName); err != nil && !lxd.IsNotFound(err) {
			return fmt.Errorf("delete instance %s: %w", spec.InstanceName, err)
		}

		logger.Info("deleted instance")
	}

	// Cleanup must not block teardown: a leftover image only costs disk space.
	if err = p.cleanupImages(ctx, logger, spec.Project); err != nil {
		logger.Warn("image cleanup failed", zap.Error(err))
	}

	return nil
}

// cleanupImages deletes this provider's images that no instance uses and that are
// older than imageMinAge.
func (p *Provisioner) cleanupImages(ctx context.Context, logger *zap.Logger, project string) error {
	p.imageMu.Lock()
	defer p.imageMu.Unlock()

	images, err := p.lxd.ListImages(ctx, project)
	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}

	inUse := map[string]struct{}{}

	// Every allowed project, not only this one: with features.images off they all
	// draw from the same image store. A listing error aborts, so an unreadable
	// project never makes an image look unused.
	for _, other := range p.allowedProjects {
		instances, listErr := p.lxd.ListInstances(ctx, other)
		if listErr != nil {
			return fmt.Errorf("list instances in project %s: %w", other, listErr)
		}

		for _, inst := range instances {
			if fp := inst.Config[configBaseImage]; fp != "" {
				inUse[fp] = struct{}{}
			}
		}
	}

	cutoff := p.now().Add(-p.imageMinAge)

	for _, img := range images {
		if img.Properties[imagePropProviderID] != p.providerID {
			continue
		}

		if _, used := inUse[img.Fingerprint]; used || img.UploadedAt.After(cutoff) {
			continue
		}

		if err = p.lxd.DeleteImage(ctx, project, img.Fingerprint); err != nil && !lxd.IsNotFound(err) {
			return fmt.Errorf("delete image %s: %w", img.Fingerprint, err)
		}

		logger.Info("deleted unused image", zap.String("fingerprint", img.Fingerprint))
	}

	return nil
}
