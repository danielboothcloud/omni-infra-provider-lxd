package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/canonical/lxd/shared/api"
	"github.com/siderolabs/omni/client/pkg/imagefactory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"go.yaml.in/yaml/v4"

	"github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/lxd/lxdtest"
)

const testSchematic = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"

func TestImageAlias(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "talos-1.14.5-37656798", imageAlias("1.14.5", testSchematic))
	assert.Equal(t, "talos-1.14.5-37656798", imageAlias("v1.14.5", testSchematic))
	assert.Equal(t, "talos-1.14.5-abc", imageAlias("1.14.5", "abc"))
}

func TestMediaSpec(t *testing.T) {
	t.Parallel()

	spec := mediaSpec()

	assert.Equal(t, imagefactory.InstallationMediaKindDisk, spec.Kind)
	assert.Equal(t, "nocloud", spec.Platform)
	assert.Equal(t, "amd64", spec.Architecture)
	assert.Equal(t, "qcow2", spec.Format)
	assert.False(t, spec.SecureBoot)
}

func TestImageMetadata(t *testing.T) {
	t.Parallel()

	created := time.Unix(1_800_000_000, 0)

	data, err := imageMetadata("v1.14.5", testSchematic, created)
	require.NoError(t, err)

	tr := tar.NewReader(bytes.NewReader(data))

	hdr, err := tr.Next()
	require.NoError(t, err)
	assert.Equal(t, "metadata.yaml", hdr.Name)

	content, err := io.ReadAll(tr)
	require.NoError(t, err)

	var meta imageMetadataFile
	require.NoError(t, yaml.Unmarshal(content, &meta))

	assert.Equal(t, imageMetadataFile{
		Architecture: "x86_64",
		CreationDate: 1_800_000_000,
		Properties: map[string]string{
			"description": "Talos Linux v1.14.5 (Omni, schematic 37656798)",
			"os":          "Talos",
			"release":     "1.14.5",
		},
	}, meta)

	_, err = tr.Next()
	assert.ErrorIs(t, err, io.EOF, "the tarball holds only metadata.yaml")
}

func testImageRequest() imageRequest {
	return imageRequest{
		Project:      "ops",
		Alias:        imageAlias("1.14.5", testSchematic),
		TalosVersion: "1.14.5",
		Media:        imagefactory.InstallationMedia{SchematicID: testSchematic, URL: "https://factory.example/image.qcow2"},
	}
}

// staticFetch returns the same disk content and counts calls.
func staticFetch(calls *atomic.Int32, content string) fetchFunc {
	return func(context.Context, imagefactory.InstallationMedia) (io.ReadCloser, error) {
		calls.Add(1)

		return io.NopCloser(strings.NewReader(content)), nil
	}
}

// waitReady polls ensure like the provision step does, until the image is ready.
func waitReady(t *testing.T, imp *importer, req imageRequest) string {
	t.Helper()

	var fingerprint string

	require.Eventually(t, func() bool {
		fp, ready, err := imp.ensure(t.Context(), zaptest.NewLogger(t), req)
		require.NoError(t, err)

		fingerprint = fp

		return ready
	}, 5*time.Second, 10*time.Millisecond)

	return fingerprint
}

func TestImporterUsesExistingAlias(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	req := testImageRequest()
	fake.AddImage("ops", api.Image{Fingerprint: "existing"}, req.Alias)

	var calls atomic.Int32

	imp := newImporter(fake, staticFetch(&calls, "disk"), "lxd")

	fp, ready, err := imp.ensure(t.Context(), zaptest.NewLogger(t), req)
	require.NoError(t, err)
	assert.True(t, ready)
	assert.Equal(t, "existing", fp)
	assert.Zero(t, calls.Load(), "an existing alias needs no download")
	assert.Zero(t, fake.Calls("UploadImage"))
}

func TestImporterImportsOnceForConcurrentRequests(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	req := testImageRequest()

	var calls atomic.Int32

	imp := newImporter(fake, staticFetch(&calls, "disk"), "lxd")

	var wg sync.WaitGroup

	for range 5 {
		wg.Go(func() {
			_, _, err := imp.ensure(t.Context(), zaptest.NewLogger(t), req)
			assert.NoError(t, err)
		})
	}

	wg.Wait()

	fp := waitReady(t, imp, req)

	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, 1, fake.Calls("UploadImage"))

	alias, err := fake.GetImageAlias(t.Context(), "ops", req.Alias)
	require.NoError(t, err)
	assert.Equal(t, fp, alias.Target)

	img := fake.Image("ops", fp)
	require.NotNil(t, img)
	assert.Equal(t, map[string]string{
		imagePropProviderID:   "lxd",
		imagePropSchematic:    testSchematic,
		imagePropTalosVersion: "1.14.5",
	}, img.Properties)

	// Later requests find the alias and start nothing.
	fp2, ready, err := imp.ensure(t.Context(), zaptest.NewLogger(t), req)
	require.NoError(t, err)
	assert.True(t, ready)
	assert.Equal(t, fp, fp2)
	assert.Equal(t, int32(1), calls.Load())
}

func TestImporterRetriesAfterFailure(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	req := testImageRequest()

	var calls atomic.Int32

	var fail atomic.Bool

	fail.Store(true)

	imp := newImporter(fake, func(context.Context, imagefactory.InstallationMedia) (io.ReadCloser, error) {
		calls.Add(1)

		if fail.Load() {
			return nil, errors.New("factory unavailable")
		}

		return io.NopCloser(strings.NewReader("disk")), nil
	}, "lxd")

	_, ready, err := imp.ensure(t.Context(), zaptest.NewLogger(t), req)
	require.NoError(t, err)
	require.False(t, ready)

	require.Eventually(t, func() bool {
		_, _, err = imp.ensure(t.Context(), zaptest.NewLogger(t), req)

		return err != nil
	}, 5*time.Second, 10*time.Millisecond)
	assert.ErrorContains(t, err, "factory unavailable")

	// The failed job is gone, so the next call starts a fresh import. Each import
	// downloads from the start (no partial download is kept).
	fail.Store(false)

	waitReady(t, imp, req)
	assert.Equal(t, int32(2), calls.Load())
}

func TestImporterAliasConflictUsesWinner(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	req := testImageRequest()

	// Another provider process names its own image while this import downloads.
	imp := newImporter(fake, func(context.Context, imagefactory.InstallationMedia) (io.ReadCloser, error) {
		fake.AddImage("ops", api.Image{Fingerprint: "winner"}, req.Alias)

		return io.NopCloser(strings.NewReader("disk")), nil
	}, "lxd")

	_, _, err := imp.ensure(t.Context(), zaptest.NewLogger(t), req)
	require.NoError(t, err)

	fp := waitReady(t, imp, req)

	assert.Equal(t, "winner", fp)
	assert.Equal(t, 1, fake.Calls("DeleteImage"), "the losing copy is deleted")

	images, err := fake.ListImages(t.Context(), "ops")
	require.NoError(t, err)
	require.Len(t, images, 1)
	assert.Equal(t, "winner", images[0].Fingerprint)
}

func TestImporterReportsLXDErrors(t *testing.T) {
	t.Parallel()

	fake := lxdtest.New()
	fake.Fail["GetImageAlias"] = api.StatusErrorf(http.StatusForbidden, "Certificate is restricted")

	var calls atomic.Int32

	imp := newImporter(fake, staticFetch(&calls, "disk"), "lxd")

	_, ready, err := imp.ensure(t.Context(), zaptest.NewLogger(t), testImageRequest())
	assert.False(t, ready)
	assert.ErrorContains(t, err, "Certificate is restricted")
	assert.Zero(t, calls.Load(), "a lookup error must not start an import")
}

func TestHTTPFetch(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "forbidden", http.StatusForbidden)

			return
		}

		_, _ = io.WriteString(w, "qcow2-bytes")
	}))
	t.Cleanup(srv.Close)

	fetch := httpFetch(srv.Client())

	body, err := fetch(t.Context(), imagefactory.InstallationMedia{
		URL:     srv.URL + "/image?token=abc",
		Headers: http.Header{"Authorization": {"Bearer secret"}},
	})
	require.NoError(t, err)

	content, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	assert.Equal(t, "qcow2-bytes", string(content))

	_, err = fetch(t.Context(), imagefactory.InstallationMedia{
		URL:              srv.URL + "/image?token=abc",
		ImageFactoryHost: "factory.example",
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "403")
	assert.NotContains(t, err.Error(), "token=abc")
}

func TestHTTPFetchHidesURLOnTransportError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL + "/image?token=abc"
	srv.Close()

	_, err := httpFetch(http.DefaultClient)(t.Context(), imagefactory.InstallationMedia{
		URL:              url,
		ImageFactoryHost: "factory.example",
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "factory.example")
	assert.NotContains(t, err.Error(), "token=abc")
}
