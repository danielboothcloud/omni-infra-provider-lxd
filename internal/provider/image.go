package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v4"

	"github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/lxd"
)

// Image properties that mark an image as imported by this provider. Image cleanup
// deletes only images that carry the provider ID, because the provider's LXD
// certificate can reach every image in the shared store (ops has features.images off).
const (
	imagePropProviderID   = "omni.provider-id"
	imagePropSchematic    = "omni.schematic"
	imagePropTalosVersion = "omni.talos-version"
)

const (
	// Only amd64 is supported: the MicroCloud members are x86_64.
	mediaArchitecture = "amd64"
	lxdArchitecture   = "x86_64"

	// The factory may build the image on first request, and the upload copies it into
	// the storage pool, so allow much more than a plain 220 MiB transfer.
	importTimeout = 30 * time.Minute

	// The import runs in the background, so this only sets how soon a step notices
	// that it finished.
	importPollInterval = 10 * time.Second

	// The URL is used once, right away, but the import can wait behind others.
	downloadTokenTTL = time.Hour

	schematicPrefixLength = 8
)

// mediaSpec is the factory medium for an LXD VM disk.
//
// The join kernel args stay in the schematic (no WithoutConnectionParams): there is no
// cidata disk, so the kernel command line is the only way the join config reaches the
// machine.
func mediaSpec() provision.MediaSpec {
	return provision.MediaSpec{
		MediaSpec: imagefactory.MediaSpec{
			Kind:         imagefactory.InstallationMediaKindDisk,
			Platform:     "nocloud",
			Architecture: mediaArchitecture,
			Format:       "qcow2",
		},
		DownloadTokenTTL: downloadTokenTTL,
	}
}

// imageAlias names the LXD image for a Talos version and schematic.
//
// The schematic prefix tells images apart that differ only in kernel args, such as a
// new join token. Eight hex characters are enough for the few schematics one Omni has.
func imageAlias(talosVersion, schematicID string) string {
	return fmt.Sprintf("talos-%s-%s", normalizeVersion(talosVersion), shortSchematic(schematicID))
}

func normalizeVersion(talosVersion string) string {
	return strings.TrimPrefix(talosVersion, "v")
}

func shortSchematic(schematicID string) string {
	if len(schematicID) > schematicPrefixLength {
		return schematicID[:schematicPrefixLength]
	}

	return schematicID
}

// imageMetadataFile is LXD's metadata.yaml. LXD rejects a split image without one.
type imageMetadataFile struct {
	Properties   map[string]string `yaml:"properties"`
	Architecture string            `yaml:"architecture"`
	CreationDate int64             `yaml:"creation_date"`
}

// imageMetadata returns the metadata tarball for a Talos disk image.
func imageMetadata(talosVersion, schematicID string, created time.Time) ([]byte, error) {
	version := normalizeVersion(talosVersion)

	content, err := yaml.Marshal(imageMetadataFile{
		Architecture: lxdArchitecture,
		CreationDate: created.Unix(),
		Properties: map[string]string{
			"description": fmt.Sprintf("Talos Linux v%s (Omni, schematic %s)", version, shortSchematic(schematicID)),
			"os":          "Talos",
			"release":     version,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal image metadata: %w", err)
	}

	var buf bytes.Buffer

	tw := tar.NewWriter(&buf)

	if err = tw.WriteHeader(&tar.Header{
		Name:    "metadata.yaml",
		Mode:    0o644,
		Size:    int64(len(content)),
		ModTime: created,
	}); err != nil {
		return nil, fmt.Errorf("write image metadata: %w", err)
	}

	if _, err = tw.Write(content); err != nil {
		return nil, fmt.Errorf("write image metadata: %w", err)
	}

	if err = tw.Close(); err != nil {
		return nil, fmt.Errorf("write image metadata: %w", err)
	}

	return buf.Bytes(), nil
}

// fetchFunc opens the installation medium for reading. The caller closes the body.
type fetchFunc func(ctx context.Context, media imagefactory.InstallationMedia) (io.ReadCloser, error)

// httpFetch fetches media over HTTP, sending the headers Omni returned.
//
// Errors name only the factory host: the URL can carry a download token.
func httpFetch(client *http.Client) fetchFunc {
	return func(ctx context.Context, media imagefactory.InstallationMedia) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, media.URL, nil)
		if err != nil {
			return nil, fmt.Errorf("build image request for %s: %w", media.ImageFactoryHost, stripURL(err))
		}

		for name, values := range media.Headers {
			req.Header[name] = values
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("download image from %s: %w", media.ImageFactoryHost, stripURL(err))
		}

		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()

			return nil, fmt.Errorf("download image from %s: %s", media.ImageFactoryHost, resp.Status)
		}

		return resp.Body, nil
	}
}

// stripURL drops the URL that net/http puts in its errors.
func stripURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}

	return err
}

// imageRequest identifies the image one machine request needs.
type imageRequest struct {
	Media        imagefactory.InstallationMedia
	Project      string
	Alias        string
	TalosVersion string
}

// importer imports each image once, in the background, and shares the result between
// machine requests that need the same alias.
//
// A provision step must not block for the length of an import, so ensure starts the
// import and the step polls it with provision.NewRetryInterval.
type importer struct {
	lxd        lxd.Client
	fetch      fetchFunc
	now        func() time.Time
	jobs       map[string]*importJob
	providerID string
	mu         sync.Mutex
}

type importJob struct {
	done        chan struct{}
	err         error
	fingerprint string
}

func newImporter(client lxd.Client, fetch fetchFunc, providerID string) *importer {
	return &importer{
		lxd:        client,
		fetch:      fetch,
		now:        time.Now,
		jobs:       map[string]*importJob{},
		providerID: providerID,
	}
}

// ensure returns the image fingerprint once the image exists. ready is false while an
// import runs. A failed import returns its error once; the next call starts again.
//
// The lock covers the alias lookup so that two requests for a new alias start one
// import, not two. The lookup is a single quick LXD call.
func (i *importer) ensure(ctx context.Context, logger *zap.Logger, req imageRequest) (fingerprint string, ready bool, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	key := req.Project + "/" + req.Alias

	if job, ok := i.jobs[key]; ok {
		select {
		case <-job.done:
			delete(i.jobs, key)

			if job.err != nil {
				return "", false, job.err
			}

			return job.fingerprint, true, nil
		default:
			return "", false, nil
		}
	}

	alias, err := i.lxd.GetImageAlias(ctx, req.Project, req.Alias)
	if err == nil {
		return alias.Target, true, nil
	}

	if !lxd.IsNotFound(err) {
		return "", false, fmt.Errorf("look up image alias %s: %w", req.Alias, err)
	}

	job := &importJob{done: make(chan struct{})}
	i.jobs[key] = job

	// Detached from the step's context, which ends when the step returns; the timeout
	// bounds the import instead.
	importCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), importTimeout)

	go func() {
		defer close(job.done)
		defer cancel()

		job.fingerprint, job.err = i.run(importCtx, logger, req)
	}()

	logger.Info("started image import", zap.String("alias", req.Alias), zap.String("project", req.Project))

	return "", false, nil
}

// run downloads the medium and streams it into LXD, then names it.
func (i *importer) run(ctx context.Context, logger *zap.Logger, req imageRequest) (string, error) {
	schematicID := req.Media.SchematicID

	metadata, err := imageMetadata(req.TalosVersion, schematicID, i.now())
	if err != nil {
		return "", err
	}

	body, err := i.fetch(ctx, req.Media)
	if err != nil {
		return "", err
	}

	defer body.Close()

	fingerprint, err := i.lxd.UploadImage(ctx, req.Project, lxd.ImageUpload{
		Metadata: bytes.NewReader(metadata),
		Disk:     body,
		Properties: map[string]string{
			imagePropProviderID:   i.providerID,
			imagePropSchematic:    schematicID,
			imagePropTalosVersion: normalizeVersion(req.TalosVersion),
		},
	})
	if err != nil {
		return "", fmt.Errorf("import image %s: %w", req.Alias, err)
	}

	description := fmt.Sprintf("Talos v%s for Omni provider %s", normalizeVersion(req.TalosVersion), i.providerID)

	err = i.lxd.CreateImageAlias(ctx, req.Project, req.Alias, fingerprint, description)
	if err == nil {
		logger.Info("imported image", zap.String("alias", req.Alias), zap.String("fingerprint", fingerprint))

		return fingerprint, nil
	}

	if !lxd.IsConflict(err) {
		// The image stays without an alias; image cleanup removes it later.
		return "", fmt.Errorf("create image alias %s: %w", req.Alias, err)
	}

	// Another provider process created the alias first. Use its image, so that every
	// machine for this alias boots the same one, and drop the copy made here.
	alias, err := i.lxd.GetImageAlias(ctx, req.Project, req.Alias)
	if err != nil {
		return "", fmt.Errorf("look up image alias %s: %w", req.Alias, err)
	}

	if alias.Target != fingerprint {
		if delErr := i.lxd.DeleteImage(ctx, req.Project, fingerprint); delErr != nil && !lxd.IsNotFound(delErr) {
			logger.Warn("failed to delete duplicate image", zap.String("fingerprint", fingerprint), zap.Error(delErr))
		}
	}

	return alias.Target, nil
}
