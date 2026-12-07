package lxd

import (
	"context"
	"fmt"

	lxdclient "github.com/canonical/lxd/client"
	"github.com/canonical/lxd/shared/api"
)

// adapter implements Client over the official client.
//
// The official client's plain requests use the context given at connect time, not a
// per-call one; ctx here only bounds the waits for LXD operations.
type adapter struct {
	server lxdclient.InstanceServer
}

var _ Client = (*adapter)(nil)

// NewClient wraps an InstanceServer.
func NewClient(server lxdclient.InstanceServer) Client {
	return &adapter{server: server}
}

func (a *adapter) GetServer(context.Context) (*api.Server, error) {
	server, _, err := a.server.GetServer()
	if err != nil {
		return nil, fmt.Errorf("get server: %w", err)
	}

	return server, nil
}

func (a *adapter) GetInstance(_ context.Context, project, name string) (*api.Instance, error) {
	instance, _, err := a.server.UseProject(project).GetInstance(name)
	if err != nil {
		return nil, fmt.Errorf("get instance: %w", err)
	}

	return instance, nil
}

func (a *adapter) ListInstances(_ context.Context, project string) ([]api.Instance, error) {
	instances, err := a.server.UseProject(project).GetInstances(lxdclient.GetInstancesArgs{
		InstanceType: api.InstanceTypeAny,
	})
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}

	return instances, nil
}

func (a *adapter) ListAllInstances(context.Context) ([]api.Instance, error) {
	// GetInstances sets recursion=1, which includes expanded_config.
	instances, err := a.server.GetInstances(lxdclient.GetInstancesArgs{
		InstanceType: api.InstanceTypeAny,
		AllProjects:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("list instances in all projects: %w", err)
	}

	return instances, nil
}

func (a *adapter) ListClusterMembers(context.Context) ([]api.ClusterMember, error) {
	members, err := a.server.GetClusterMembers()
	if err != nil {
		return nil, fmt.Errorf("list cluster members: %w", err)
	}

	return members, nil
}

func (a *adapter) GetMemberResources(_ context.Context, member string) (*api.Resources, error) {
	resources, err := a.server.UseTarget(member).GetServerResources()
	if err != nil {
		return nil, fmt.Errorf("get resources of member %s: %w", member, err)
	}

	return resources, nil
}

func (a *adapter) CreateInstance(ctx context.Context, project, target string, req api.InstancesPost) error {
	server := a.server.UseProject(project)
	if target != "" {
		server = server.UseTarget(target)
	}

	return wait(ctx, "create instance", func() (lxdclient.Operation, error) {
		return server.CreateInstance(req)
	})
}

func (a *adapter) UpdateInstanceState(ctx context.Context, project, name string, req api.InstanceStatePut) error {
	return wait(ctx, req.Action+" instance", func() (lxdclient.Operation, error) {
		// An empty ETag skips the concurrency check, which is safe for a state change.
		return a.server.UseProject(project).UpdateInstanceState(name, req, "")
	})
}

func (a *adapter) DeleteInstance(ctx context.Context, project, name string) error {
	return wait(ctx, "delete instance", func() (lxdclient.Operation, error) {
		return a.server.UseProject(project).DeleteInstance(name, true)
	})
}

func (a *adapter) GetImageAlias(_ context.Context, project, name string) (*api.ImageAliasesEntry, error) {
	alias, _, err := a.server.UseProject(project).GetImageAlias(name)
	if err != nil {
		return nil, fmt.Errorf("get image alias: %w", err)
	}

	return alias, nil
}

func (a *adapter) ListImages(_ context.Context, project string) ([]api.Image, error) {
	images, err := a.server.UseProject(project).GetImages()
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}

	return images, nil
}

func (a *adapter) UploadImage(ctx context.Context, project string, upload ImageUpload) (string, error) {
	op, err := a.server.UseProject(project).CreateImage(
		api.ImagesPost{ImagePut: api.ImagePut{Properties: upload.Properties}},
		&lxdclient.ImageCreateArgs{
			MetaFile:   upload.Metadata,
			MetaName:   "metadata.tar",
			RootfsFile: upload.Disk,
			RootfsName: "disk.qcow2",
			Type:       string(api.InstanceTypeVM),
		},
	)
	if err != nil {
		return "", fmt.Errorf("upload image: %w", err)
	}

	if err = op.WaitContext(ctx); err != nil {
		return "", fmt.Errorf("upload image: %w", err)
	}

	fingerprint, ok := op.Get().Metadata["fingerprint"].(string)
	if !ok || fingerprint == "" {
		return "", ErrNoFingerprint
	}

	return fingerprint, nil
}

func (a *adapter) CreateImageAlias(_ context.Context, project, name, fingerprint, description string) error {
	req := api.ImageAliasesPost{}
	req.Name = name
	req.Target = fingerprint
	req.Description = description

	if err := a.server.UseProject(project).CreateImageAlias(req); err != nil {
		return fmt.Errorf("create image alias: %w", err)
	}

	return nil
}

func (a *adapter) DeleteImage(ctx context.Context, project, fingerprint string) error {
	return wait(ctx, "delete image", func() (lxdclient.Operation, error) {
		return a.server.UseProject(project).DeleteImage(fingerprint)
	})
}

// wait keeps the LXD status error intact (wrapped with %w) so IsNotFound still works.
func wait(ctx context.Context, what string, start func() (lxdclient.Operation, error)) error {
	op, err := start()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	if err = op.WaitContext(ctx); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	return nil
}
