// Package lxdtest provides an in-memory lxd.Client for tests.
package lxdtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/canonical/lxd/shared/api"
	"github.com/google/uuid"

	"github.com/danielboothcloud/omni-infra-provider-lxd/internal/lxd"
)

// DefaultLocation is the member the fake reports when a create has no target.
const DefaultLocation = "member-1"

// Fake keeps LXD state in maps keyed by project.
//
// It models only the behaviour the provisioner relies on: 404 and 409 status errors,
// a generated volatile.uuid, image lookup by fingerprint, and alias removal when an
// image is deleted. It does not model features.images, so a test uses one project
// for both instances and images. It does not model profiles: ExpandedConfig is the
// instance config, unless a test adds an instance with its own ExpandedConfig.
type Fake struct {
	// Now gives image upload times, so tests can control image age.
	Now func() time.Time
	// Fail makes the named method (for example "CreateInstance") return the error
	// until the test removes the entry.
	Fail map[string]error
	// BeforeCreateInstance runs at the start of CreateInstance, without the lock, so it
	// can call AddInstance to model another client that takes the name first. A
	// non-nil error is returned from CreateInstance. Set it before the code under test
	// runs.
	BeforeCreateInstance func(project string, req api.InstancesPost) error

	Server api.Server

	instances map[string]map[string]*api.Instance
	images    map[string]map[string]*api.Image
	aliases   map[string]map[string]*api.ImageAliasesEntry
	calls     map[string]int
	failOnce  map[string]error
	// members and memberMemory are empty until AddMember: a fake without members
	// models a server that is not clustered.
	members      map[string]api.ClusterMember
	memberMemory map[string]uint64

	mu sync.Mutex
}

var _ lxd.Client = (*Fake)(nil)

// New returns an empty fake whose server reports a trusted client.
func New() *Fake {
	return &Fake{
		Now:       time.Now,
		Fail:      map[string]error{},
		Server:    api.Server{ServerUntrusted: api.ServerUntrusted{Auth: "trusted"}},
		instances: map[string]map[string]*api.Instance{},
		images:    map[string]map[string]*api.Image{},
		aliases:   map[string]map[string]*api.ImageAliasesEntry{},
		calls:     map[string]int{},
		failOnce:  map[string]error{},

		members:      map[string]api.ClusterMember{},
		memberMemory: map[string]uint64{},
	}
}

// AddMember stores a cluster member with totalMemory bytes of RAM. An empty Status
// becomes "Online".
func (f *Fake) AddMember(member api.ClusterMember, totalMemory uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if member.Status == "" {
		member.Status = "Online"
	}

	member.Groups = slices.Clone(member.Groups)
	member.Config = maps.Clone(member.Config)
	f.members[member.ServerName] = member
	f.memberMemory[member.ServerName] = totalMemory
}

// FailOnce makes the next call of the named method return err. Unlike Fail, it is
// safe to call while the code under test runs, for example from BeforeCreateInstance.
func (f *Fake) FailOnce(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.failOnce[method] = err
}

// RemoveInstance deletes an instance as another client would, without counting a call.
func (f *Fake) RemoveInstance(project, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.instances[project], name)
}

// InstanceNames returns the sorted names of the instances in a project.
func (f *Fake) InstanceNames(project string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Sorted(maps.Keys(f.instances[project]))
}

// Clear removes an injected error. Use it instead of writing Fail while the code
// under test runs, which would race.
func (f *Fake) Clear(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.Fail, method)
}

// Calls returns how many times the named method ran.
func (f *Fake) Calls(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls[method]
}

// AddInstance stores an instance as is, for state the provider did not create.
func (f *Fake) AddInstance(project string, inst api.Instance) {
	f.mu.Lock()
	defer f.mu.Unlock()

	inst.Project = project
	projectMap(f.instances, project)[inst.Name] = cloneInstance(&inst)
}

// AddImage stores an image, and an alias for it when alias is not empty.
func (f *Fake) AddImage(project string, img api.Image, alias string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	stored := img
	stored.Properties = maps.Clone(img.Properties)
	projectMap(f.images, project)[img.Fingerprint] = &stored

	if alias != "" {
		entry := &api.ImageAliasesEntry{Name: alias}
		entry.Target = img.Fingerprint
		projectMap(f.aliases, project)[alias] = entry
	}
}

// Instance returns a copy of a stored instance, or nil.
func (f *Fake) Instance(project, name string) *api.Instance {
	f.mu.Lock()
	defer f.mu.Unlock()

	inst, ok := f.instances[project][name]
	if !ok {
		return nil
	}

	return cloneInstance(inst)
}

// Image returns a copy of a stored image, or nil.
func (f *Fake) Image(project, fingerprint string) *api.Image {
	f.mu.Lock()
	defer f.mu.Unlock()

	img, ok := f.images[project][fingerprint]
	if !ok {
		return nil
	}

	clone := *img
	clone.Properties = maps.Clone(img.Properties)

	return &clone
}

// record counts the call and returns the injected error, if any. The caller holds f.mu.
func (f *Fake) record(method string) error {
	f.calls[method]++

	if err, ok := f.failOnce[method]; ok {
		delete(f.failOnce, method)

		return err
	}

	return f.Fail[method]
}

func (f *Fake) GetServer(context.Context) (*api.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("GetServer")

	if err != nil {
		return nil, err
	}

	server := f.Server

	return &server, nil
}

func (f *Fake) GetInstance(_ context.Context, project, name string) (*api.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("GetInstance")

	if err != nil {
		return nil, err
	}

	inst, ok := f.instances[project][name]
	if !ok {
		return nil, notFound("Instance")
	}

	return cloneInstance(inst), nil
}

func (f *Fake) ListInstances(_ context.Context, project string) ([]api.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("ListInstances")

	if err != nil {
		return nil, err
	}

	names := slices.Sorted(maps.Keys(f.instances[project]))
	out := make([]api.Instance, 0, len(names))

	for _, name := range names {
		out = append(out, *cloneInstance(f.instances[project][name]))
	}

	return out, nil
}

// ListAllInstances returns the instances of all projects, sorted by project and name.
func (f *Fake) ListAllInstances(context.Context) ([]api.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.record("ListAllInstances"); err != nil {
		return nil, err
	}

	var out []api.Instance

	for _, project := range slices.Sorted(maps.Keys(f.instances)) {
		for _, name := range slices.Sorted(maps.Keys(f.instances[project])) {
			out = append(out, *cloneInstance(f.instances[project][name]))
		}
	}

	return out, nil
}

// ListClusterMembers returns the members sorted by name. Without members it fails as
// LXD does on a server that is not clustered.
func (f *Fake) ListClusterMembers(context.Context) ([]api.ClusterMember, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.record("ListClusterMembers"); err != nil {
		return nil, err
	}

	if len(f.members) == 0 {
		return nil, api.StatusErrorf(http.StatusInternalServerError, "Server is not clustered")
	}

	out := make([]api.ClusterMember, 0, len(f.members))
	for _, name := range slices.Sorted(maps.Keys(f.members)) {
		member := f.members[name]
		member.Groups = slices.Clone(member.Groups)
		member.Config = maps.Clone(member.Config)
		out = append(out, member)
	}

	return out, nil
}

func (f *Fake) GetMemberResources(_ context.Context, member string) (*api.Resources, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.record("GetMemberResources"); err != nil {
		return nil, err
	}

	total, ok := f.memberMemory[member]
	if !ok {
		return nil, notFound("Cluster member")
	}

	resources := &api.Resources{}
	resources.Memory.Total = total

	return resources, nil
}

func (f *Fake) CreateInstance(_ context.Context, project, target string, req api.InstancesPost) error {
	if f.BeforeCreateInstance != nil {
		if err := f.BeforeCreateInstance(project, req); err != nil {
			f.mu.Lock()
			f.calls["CreateInstance"]++
			f.mu.Unlock()

			return err
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("CreateInstance")

	if err != nil {
		return err
	}

	if _, ok := f.instances[project][req.Name]; ok {
		return api.StatusErrorf(http.StatusConflict, "Instance %q already exists", req.Name)
	}

	if _, ok := f.images[project][req.Source.Fingerprint]; !ok {
		return notFound("Image")
	}

	location := target
	if location == "" || location[0] == '@' {
		location = DefaultLocation
	}

	config := maps.Clone(req.Config)
	if config == nil {
		config = map[string]string{}
	}

	config["volatile.uuid"] = uuid.NewString()
	// LXD records the source image here; image cleanup reads it.
	config["volatile.base_image"] = req.Source.Fingerprint

	status, code := "Stopped", api.Stopped
	if req.Start {
		status, code = "Running", api.Running
	}

	projectMap(f.instances, project)[req.Name] = &api.Instance{
		Name:        req.Name,
		Description: req.Description,
		Project:     project,
		Location:    location,
		Type:        string(req.Type),
		Status:      status,
		StatusCode:  code,
		Profiles:    slices.Clone(req.Profiles),
		Config:      config,
		// LXD renders the profiles into ExpandedConfig; the fake has none.
		ExpandedConfig: maps.Clone(config),
		Devices:        cloneDevices(req.Devices),
	}

	return nil
}

func (f *Fake) UpdateInstanceState(_ context.Context, project, name string, req api.InstanceStatePut) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("UpdateInstanceState")

	if err != nil {
		return err
	}

	inst, ok := f.instances[project][name]
	if !ok {
		return notFound("Instance")
	}

	switch req.Action {
	case "start":
		inst.Status, inst.StatusCode = "Running", api.Running
	case "stop":
		inst.Status, inst.StatusCode = "Stopped", api.Stopped
	default:
		return api.StatusErrorf(http.StatusBadRequest, "unknown action %q", req.Action)
	}

	return nil
}

func (f *Fake) DeleteInstance(_ context.Context, project, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("DeleteInstance")

	if err != nil {
		return err
	}

	if _, ok := f.instances[project][name]; !ok {
		return notFound("Instance")
	}

	delete(f.instances[project], name)

	return nil
}

func (f *Fake) GetImageAlias(_ context.Context, project, name string) (*api.ImageAliasesEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("GetImageAlias")

	if err != nil {
		return nil, err
	}

	alias, ok := f.aliases[project][name]
	if !ok {
		return nil, notFound("Image alias")
	}

	clone := *alias

	return &clone, nil
}

func (f *Fake) ListImages(_ context.Context, project string) ([]api.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("ListImages")

	if err != nil {
		return nil, err
	}

	fingerprints := slices.Sorted(maps.Keys(f.images[project]))
	out := make([]api.Image, 0, len(fingerprints))

	for _, fp := range fingerprints {
		img := *f.images[project][fp]
		img.Properties = maps.Clone(img.Properties)
		out = append(out, img)
	}

	return out, nil
}

// UploadImage reads both streams outside the lock, as a real upload takes time, and
// derives the fingerprint from their content, as LXD does.
func (f *Fake) UploadImage(_ context.Context, project string, upload lxd.ImageUpload) (string, error) {
	f.mu.Lock()
	err := f.record("UploadImage")
	f.mu.Unlock()

	if err != nil {
		return "", err
	}

	hash := sha256.New()

	if _, err = io.Copy(hash, upload.Metadata); err != nil {
		return "", err
	}

	if _, err = io.Copy(hash, upload.Disk); err != nil {
		return "", err
	}

	fingerprint := hex.EncodeToString(hash.Sum(nil))

	f.mu.Lock()
	defer f.mu.Unlock()

	projectMap(f.images, project)[fingerprint] = &api.Image{
		Fingerprint: fingerprint,
		Type:        string(api.InstanceTypeVM),
		UploadedAt:  f.Now(),
		Properties:  maps.Clone(upload.Properties),
	}

	return fingerprint, nil
}

func (f *Fake) CreateImageAlias(_ context.Context, project, name, fingerprint, description string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("CreateImageAlias")

	if err != nil {
		return err
	}

	if _, ok := f.aliases[project][name]; ok {
		return api.StatusErrorf(http.StatusConflict, "Alias %q already exists", name)
	}

	if _, ok := f.images[project][fingerprint]; !ok {
		return notFound("Image")
	}

	entry := &api.ImageAliasesEntry{Name: name}
	entry.Target = fingerprint
	entry.Description = description
	projectMap(f.aliases, project)[name] = entry

	return nil
}

func (f *Fake) DeleteImage(_ context.Context, project, fingerprint string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	err := f.record("DeleteImage")

	if err != nil {
		return err
	}

	if _, ok := f.images[project][fingerprint]; !ok {
		return notFound("Image")
	}

	delete(f.images[project], fingerprint)

	// LXD deletes an image's aliases with it.
	for name, alias := range f.aliases[project] {
		if alias.Target == fingerprint {
			delete(f.aliases[project], name)
		}
	}

	return nil
}

func notFound(what string) error {
	return api.StatusErrorf(http.StatusNotFound, "%s not found", what)
}

// projectMap returns the per-project map, creating it on first use.
func projectMap[V any](m map[string]map[string]V, project string) map[string]V {
	inner, ok := m[project]
	if !ok {
		inner = map[string]V{}
		m[project] = inner
	}

	return inner
}

func cloneInstance(inst *api.Instance) *api.Instance {
	clone := *inst
	clone.Config = maps.Clone(inst.Config)
	clone.ExpandedConfig = maps.Clone(inst.ExpandedConfig)
	clone.Devices = cloneDevices(inst.Devices)
	clone.Profiles = slices.Clone(inst.Profiles)

	return &clone
}

func cloneDevices(devices map[string]map[string]string) map[string]map[string]string {
	if devices == nil {
		return nil
	}

	out := make(map[string]map[string]string, len(devices))
	for name, device := range devices {
		out[name] = maps.Clone(device)
	}

	return out
}
