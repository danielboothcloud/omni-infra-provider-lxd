// Package lxd is the narrow LXD API surface the provider uses.
//
// The provisioner depends on Client instead of lxd.InstanceServer so that tests can
// use a small fake, and a call the fake lacks fails at compile time, not at run time.
package lxd

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/canonical/lxd/shared/api"
)

// Client is the subset of the LXD API the provider calls.
//
// Every project-scoped method takes the project explicitly: one provider serves several
// projects, and a project set once on a shared client would leak between provision steps.
// Methods that start an LXD operation return only after it finishes.
type Client interface {
	GetServer(ctx context.Context) (*api.Server, error)

	GetInstance(ctx context.Context, project, name string) (*api.Instance, error)
	// ListInstances returns instances of every type. Containers and VMs share one name
	// space in a project, so name selection must see both.
	ListInstances(ctx context.Context, project string) ([]api.Instance, error)
	// ListAllInstances returns the instances of every project, with ExpandedConfig. A
	// certificate restricted to some projects sees only those projects.
	ListAllInstances(ctx context.Context) ([]api.Instance, error)
	// CreateInstance places the instance on target when it is not empty (a member name
	// or "@group"), otherwise LXD's scheduler picks the member.
	CreateInstance(ctx context.Context, project, target string, req api.InstancesPost) error
	UpdateInstanceState(ctx context.Context, project, name string, req api.InstanceStatePut) error
	// DeleteInstance stops a running instance first.
	DeleteInstance(ctx context.Context, project, name string) error

	// ListClusterMembers fails on a server that is not clustered.
	ListClusterMembers(ctx context.Context) ([]api.ClusterMember, error)
	GetMemberResources(ctx context.Context, member string) (*api.Resources, error)

	GetImageAlias(ctx context.Context, project, name string) (*api.ImageAliasesEntry, error)
	ListImages(ctx context.Context, project string) ([]api.Image, error)
	// UploadImage imports a split VM image and returns its fingerprint.
	UploadImage(ctx context.Context, project string, upload ImageUpload) (string, error)
	CreateImageAlias(ctx context.Context, project, name, fingerprint, description string) error
	DeleteImage(ctx context.Context, project, fingerprint string) error
}

// ImageUpload is a split VM image: an LXD metadata tarball plus the disk.
type ImageUpload struct {
	Metadata io.Reader
	// Disk is read once, as a stream, so it can be an HTTP response body.
	Disk       io.Reader
	Properties map[string]string
}

// IsNotFound reports whether err is LXD's 404, which the provider treats as "already
// gone" or "not created yet" depending on the caller.
func IsNotFound(err error) bool {
	return api.StatusErrorCheck(err, http.StatusNotFound)
}

// IsConflict reports whether err is LXD's 409, returned when a name is already taken.
// Concurrent requests can race to create the same image alias.
func IsConflict(err error) bool {
	return api.StatusErrorCheck(err, http.StatusConflict)
}

// ErrNoFingerprint means LXD finished an image upload without reporting the fingerprint.
var ErrNoFingerprint = errors.New("image upload finished without a fingerprint")
