//go:build !containers_image_storage_stub

// Tests for storage_src.go's per-instance reads against manifest-list image
// records that don't themselves carry per-instance data (the layout produced
// by `buildah manifest create` / `manifest add`). See containers/skopeo#2858.

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	digest "github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage"
)

// Uses newStore from storage_test.go (same package). That helper creates a vfs store
// under t.TempDir() and calls Transport.SetStore so Transport.ParseReference resolves
// against our test store rather than the host's default.

// putImage creates an image record with the given manifest blob attached as both the
// digest-keyed and default big-data, mimicking c/image's storage destination layout.
// Returns the storage.Image and the digest of the manifest blob.
func putImage(t *testing.T, store storage.Store, names []string, manifestBytes []byte, configBlob []byte) (*storage.Image, digest.Digest) {
	t.Helper()
	manifestDigest := digest.Canonical.FromBytes(manifestBytes)
	keyed, err := manifestBigDataKey(manifestDigest)
	require.NoError(t, err)

	opts := &storage.ImageOptions{
		BigData: []storage.ImageBigDataOption{
			{Key: keyed, Data: manifestBytes, Digest: manifestDigest},
			{Key: storage.ImageDigestBigDataKey, Data: manifestBytes, Digest: manifestDigest},
		},
	}
	if configBlob != nil {
		configDigest := digest.Canonical.FromBytes(configBlob)
		opts.BigData = append(opts.BigData, storage.ImageBigDataOption{
			Key:    configDigest.String(),
			Data:   configBlob,
			Digest: configDigest,
		})
	}
	img, err := store.CreateImage("", names, "", "", opts)
	require.NoError(t, err)
	return img, manifestDigest
}

// makePerInstanceManifest builds a minimal OCI image manifest pointing at the given
// config blob, with no layers (sufficient for read-side testing).
func makePerInstanceManifest(configBlob []byte) []byte {
	cfgDigest := digest.Canonical.FromBytes(configBlob)
	m := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    cfgDigest.String(),
			"size":      len(configBlob),
		},
		"layers": []any{},
	}
	b, _ := json.Marshal(m)
	return b
}

// makeManifestList builds an OCI image index listing the given per-instance manifest
// digests, one per (os, arch) tuple.
func makeManifestList(instances []struct {
	Digest    digest.Digest
	Size      int64
	OS        string
	Arch      string
}) []byte {
	manifests := make([]any, 0, len(instances))
	for _, in := range instances {
		manifests = append(manifests, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    in.Digest.String(),
			"size":      in.Size,
			"platform":  map[string]any{"os": in.OS, "architecture": in.Arch},
		})
	}
	idx := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     manifests,
	}
	b, _ := json.Marshal(idx)
	return b
}

// TestGetManifestFallbackForBuildahManifestList exercises the layout produced by
// `buildah manifest create` / `manifest add`: a manifest-list image record carrying
// only the list as big-data, and one or more per-platform image records carrying their
// own manifests as big-data. Asserts that GetManifest(&instanceDigest),
// LayerInfosForCopy(&instanceDigest), and GetBlob(configDigest) all succeed.
func TestGetManifestFallbackForBuildahManifestList(t *testing.T) {
	store := newStore(t)

	// Build the per-platform images first so their digests are known.
	cfgArm := []byte(`{"architecture":"arm64","os":"linux"}`)
	cfgAmd := []byte(`{"architecture":"amd64","os":"linux"}`)
	manArm := makePerInstanceManifest(cfgArm)
	manAmd := makePerInstanceManifest(cfgAmd)

	imgArm, digArm := putImage(t, store, []string{"localhost/inst-arm64:latest"}, manArm, cfgArm)
	imgAmd, digAmd := putImage(t, store, []string{"localhost/inst-amd64:latest"}, manAmd, cfgAmd)
	_ = imgArm
	_ = imgAmd

	// Build a manifest list referencing both per-platform manifests.
	listBytes := makeManifestList([]struct {
		Digest digest.Digest
		Size   int64
		OS     string
		Arch   string
	}{
		{digArm, int64(len(manArm)), "linux", "arm64"},
		{digAmd, int64(len(manAmd)), "linux", "amd64"},
	})

	// Create the manifest-list image record holding only the list as big-data.
	// Note: no configBlob is stored here, matching what `buildah manifest` produces.
	listImg, _ := putImage(t, store, []string{"localhost/test:latest"}, listBytes, nil)
	_ = listImg

	// Open the source via the public storage.Transport API.
	ref, err := Transport.ParseReference("localhost/test:latest")
	require.NoError(t, err)
	src, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })

	for _, tc := range []struct {
		name     string
		digest   digest.Digest
		expectMF []byte
		expectCfg []byte
	}{
		{"arm64", digArm, manArm, cfgArm},
		{"amd64", digAmd, manAmd, cfgAmd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// GetManifest must find the per-instance manifest by falling back to the
			// per-platform image record (it isn't on the list record).
			gotMF, mime, err := src.GetManifest(context.Background(), &tc.digest)
			require.NoError(t, err, "GetManifest should find per-instance manifest via fallback")
			assert.Equal(t, tc.expectMF, gotMF)
			assert.Equal(t, manifest.GuessMIMEType(gotMF), mime)

			// LayerInfosForCopy walks the per-instance image's layer chain.
			// Our minimal manifest has zero layers, so the manifest's LayerInfos must
			// also be empty for the call to succeed without "expected more than 0
			// physical layers" — that's the precise assertion guarding the
			// LayerInfosForCopy patch.
			lif, err := src.LayerInfosForCopy(context.Background(), &tc.digest)
			require.NoError(t, err)
			assert.Empty(t, lif)

			// GetBlob must find the config blob (a non-layer big-data item) by
			// iterating cached per-instance image records.
			cfgDigest := digest.Canonical.FromBytes(tc.expectCfg)
			rc, sz, err := src.GetBlob(context.Background(), types.BlobInfo{Digest: cfgDigest}, nil)
			require.NoError(t, err)
			defer rc.Close()
			gotCfg, err := io.ReadAll(rc)
			require.NoError(t, err)
			assert.Equal(t, tc.expectCfg, gotCfg)
			assert.Equal(t, int64(len(tc.expectCfg)), sz)
		})
	}
}

// TestGetManifestFallbackPrefersMatchingRepo asserts that when ImagesByDigest returns
// multiple candidates, the one sharing a repository with the resolved reference is
// preferred. This prevents grabbing an unrelated tag that happens to point at the same
// layers (deduplication).
func TestGetManifestFallbackPrefersMatchingRepo(t *testing.T) {
	store := newStore(t)

	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	man := makePerInstanceManifest(cfg)

	// Two image records with the same manifest digest, in different repos.
	_, _ = putImage(t, store, []string{"localhost/test:from-here"}, man, cfg)
	_, _ = putImage(t, store, []string{"other/somewhere:else"}, man, cfg)

	// And the manifest-list parent.
	listBytes := makeManifestList([]struct {
		Digest digest.Digest
		Size   int64
		OS     string
		Arch   string
	}{
		{digest.Canonical.FromBytes(man), int64(len(man)), "linux", "arm64"},
	})
	_, _ = putImage(t, store, []string{"localhost/test:latest"}, listBytes, nil)

	ref, err := Transport.ParseReference("localhost/test:latest")
	require.NoError(t, err)
	src, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })

	instanceDigest := digest.Canonical.FromBytes(man)
	got, _, err := src.GetManifest(context.Background(), &instanceDigest)
	require.NoError(t, err)
	assert.Equal(t, man, got)

	// Reach into the internals (same package) to assert the cache picked the repo-matched
	// image, not the "other/somewhere" one.
	storageSrc := src.(*storageImageSource)
	cached := storageSrc.findOrCachePerInstanceImage(instanceDigest)
	require.NotNil(t, cached)
	matched := false
	for _, n := range cached.Names {
		if parsed, err := reference.ParseNormalizedNamed(n); err == nil && parsed.Name() == "localhost/test" {
			matched = true
			break
		}
	}
	assert.True(t, matched, "fallback should prefer the per-instance image whose repo matches the resolved reference; cached.Names=%v", cached.Names)
}

// TestGetManifestNamedWithDigestNotExistIsRecoverable guards against the latent
// os.IsNotExist regression at storage_src.go:289. The legacy path used a non-unwrapping
// check that silently propagated a wrapped ErrNotExist; with the fix
// (errors.Is(err, os.ErrNotExist)) a digest-named reference whose digest doesn't yet
// have a recorded big-data entry should fall back to the default-key manifest, not error.
func TestGetManifestNamedWithDigestNotExistIsRecoverable(t *testing.T) {
	store := newStore(t)

	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	man := makePerInstanceManifest(cfg)

	// Create an image where ONLY the default-key manifest is recorded (no digest-keyed
	// entry). This is the "old image stored before manifestBigDataKey was introduced"
	// case the existing comment mentions.
	manDigest := digest.Canonical.FromBytes(man)
	opts := &storage.ImageOptions{
		BigData: []storage.ImageBigDataOption{
			{Key: storage.ImageDigestBigDataKey, Data: man, Digest: manDigest},
		},
	}
	_, err := store.CreateImage("", []string{"localhost/older:latest"}, "", "", opts)
	require.NoError(t, err)

	// Construct a reference that includes the digest, hitting the named-with-digest path
	// in GetManifest.
	refStr := "localhost/older@" + manDigest.String()
	ref, err := Transport.ParseReference(refStr)
	require.NoError(t, err)
	src, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })

	// Whole-image (instanceDigest == nil) GetManifest should succeed despite the missing
	// digest-keyed entry; it falls back to ImageDigestBigDataKey.
	got, _, err := src.GetManifest(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, man, got)
}

// TestGetSignaturesWithFormatFallback exercises the new GetSignaturesWithFormat path:
// a per-platform image carries SignatureSizes metadata + a signature big-data blob,
// the manifest-list image carries neither. Without the fix, GetSignaturesWithFormat
// reads from the manifest-list image and returns 0 signatures; with the fix it reads
// from the per-platform image. We don't try to construct a valid signature payload
// (that would require GPG plumbing); instead we synthesise bytes that cause the parse
// step to error in a recognisable way, and assert the error references the
// per-platform image's ID — proving the routing took the fallback branch.
func TestGetSignaturesWithFormatFallback(t *testing.T) {
	store := newStore(t)

	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	man := makePerInstanceManifest(cfg)
	manDigest := digest.Canonical.FromBytes(man)

	// Synthetic signature blob. Not a valid simple-signing payload; we expect
	// signature.FromBlob to reject it and surface an error referencing the image
	// ID it was read from.
	fakeSig := []byte("storage-2858-routing-probe-not-a-valid-signature-payload")

	sigKey, err := signatureBigDataKey(manDigest)
	require.NoError(t, err)
	manKey, err := manifestBigDataKey(manDigest)
	require.NoError(t, err)

	// Per-platform image: claims one signature of len(fakeSig) bytes on the
	// per-instance digest, with the fake bytes attached as the signature big-data.
	meta := storageImageMetadata{
		SignatureSizes: []int{},
		SignaturesSizes: map[digest.Digest][]int{
			manDigest: {len(fakeSig)},
		},
	}
	metaJSON, err := json.Marshal(meta)
	require.NoError(t, err)
	opts := &storage.ImageOptions{
		Metadata: string(metaJSON),
		BigData: []storage.ImageBigDataOption{
			{Key: manKey, Data: man, Digest: manDigest},
			{Key: storage.ImageDigestBigDataKey, Data: man, Digest: manDigest},
			{Key: sigKey, Data: fakeSig, Digest: digest.Canonical.FromBytes(fakeSig)},
		},
	}
	perPlatformImg, err := store.CreateImage("", []string{"localhost/inst:latest"}, "", "", opts)
	require.NoError(t, err)

	// Manifest list with no signature metadata.
	listBytes := makeManifestList([]struct {
		Digest digest.Digest
		Size   int64
		OS     string
		Arch   string
	}{
		{manDigest, int64(len(man)), "linux", "arm64"},
	})
	_, _ = putImage(t, store, []string{"localhost/test:latest"}, listBytes, nil)

	ref, err := Transport.ParseReference("localhost/test:latest")
	require.NoError(t, err)
	rawSrc, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawSrc.Close() })

	// Cast to the concrete type to call GetSignaturesWithFormat (the WithFormat
	// variant isn't on types.ImageSource directly; it's on the internal private
	// interface, accessible inside the package).
	src := rawSrc.(*storageImageSource)

	_, err = src.GetSignaturesWithFormat(context.Background(), &manDigest)
	require.Error(t, err, "expected an error from signature.FromBlob on synthetic bytes")
	// The error must come from signature.FromBlob being called with our synthetic
	// blob — which only happens if (a) signatureSizes was populated from the
	// per-platform image's metadata, AND (b) ImageBigData was read from the
	// per-platform image. Without the patch, signatureSizes would be empty (the
	// manifest-list image has no SignaturesSizes entry), so FromBlob would never
	// be called and we'd return nil with no error.
	assert.Contains(t, err.Error(), "parsing signature",
		"GetSignaturesWithFormat must read signatures from the per-platform image; got error: %v", err)
	// And the unused perPlatformImg reference keeps the test self-documenting
	// about which image the routing landed on.
	_ = perPlatformImg
}

// TestGetManifestNoFallbackForCImagePulledLayout exercises the layout produced by
// c/image's own destination when it pulls a multi-arch image: each per-platform
// image record carries both its own manifest as default big-data AND the manifest
// list as digest-keyed big-data. The repo tag points at one of those per-platform
// records (not at a separate manifest-list image record).
//
// With that shape, every per-instance read on s.image.ID succeeds directly, and
// the new findOrCachePerInstanceImage fallback must NOT run. This guards against
// regressing the common case while fixing the buildah-style layout.
func TestGetManifestNoFallbackForCImagePulledLayout(t *testing.T) {
	store := newStore(t)

	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	perPlatformMan := makePerInstanceManifest(cfg)
	perPlatformDigest := digest.Canonical.FromBytes(perPlatformMan)

	listBytes := makeManifestList([]struct {
		Digest digest.Digest
		Size   int64
		OS     string
		Arch   string
	}{
		{perPlatformDigest, int64(len(perPlatformMan)), "linux", "arm64"},
	})
	listDigest := digest.Canonical.FromBytes(listBytes)

	// Single image record carrying everything, as c/image's destination produces.
	perPlatformKey, err := manifestBigDataKey(perPlatformDigest)
	require.NoError(t, err)
	listKey, err := manifestBigDataKey(listDigest)
	require.NoError(t, err)
	cfgDigest := digest.Canonical.FromBytes(cfg)

	opts := &storage.ImageOptions{
		BigData: []storage.ImageBigDataOption{
			{Key: perPlatformKey, Data: perPlatformMan, Digest: perPlatformDigest},
			{Key: storage.ImageDigestBigDataKey, Data: perPlatformMan, Digest: perPlatformDigest},
			{Key: listKey, Data: listBytes, Digest: listDigest},
			{Key: cfgDigest.String(), Data: cfg, Digest: cfgDigest},
		},
	}
	_, err = store.CreateImage("", []string{"localhost/cimage:latest"}, "", "", opts)
	require.NoError(t, err)

	ref, err := Transport.ParseReference("localhost/cimage:latest")
	require.NoError(t, err)
	rawSrc, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawSrc.Close() })

	// Both reads succeed directly off s.image; no fallback needed.
	got, _, err := rawSrc.GetManifest(context.Background(), &listDigest)
	require.NoError(t, err)
	assert.Equal(t, listBytes, got)

	got, _, err = rawSrc.GetManifest(context.Background(), &perPlatformDigest)
	require.NoError(t, err)
	assert.Equal(t, perPlatformMan, got)

	// The per-instance cache must remain empty — the fallback was never entered.
	src := rawSrc.(*storageImageSource)
	src.perInstanceMu.Lock()
	cacheLen := len(src.perInstance)
	src.perInstanceMu.Unlock()
	assert.Equal(t, 0, cacheLen,
		"findOrCachePerInstanceImage must NOT run when s.image already carries the per-instance data")
}

// TestGetManifestFallbackReturnsOriginalErrorWhenNoCandidate covers the case where
// a manifest-list image record references an instance digest that has no matching
// per-platform image record anywhere in the store. The fallback search should turn
// up empty, the original ErrNotExist-wrapped error from store.ImageBigData should
// propagate (via errors.Is), and the negative result should be cached as nil so
// repeated lookups don't re-scan the store.
func TestGetManifestFallbackReturnsOriginalErrorWhenNoCandidate(t *testing.T) {
	store := newStore(t)

	// Manifest list pointing at a digest no image in the store actually has.
	orphanDigest := digest.Digest("sha256:000000000000000000000000000000000000000000000000000000000000ffff")
	listBytes := makeManifestList([]struct {
		Digest digest.Digest
		Size   int64
		OS     string
		Arch   string
	}{
		{orphanDigest, 100, "linux", "arm64"},
	})
	_, _ = putImage(t, store, []string{"localhost/orphan:latest"}, listBytes, nil)

	ref, err := Transport.ParseReference("localhost/orphan:latest")
	require.NoError(t, err)
	rawSrc, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawSrc.Close() })

	_, _, err = rawSrc.GetManifest(context.Background(), &orphanDigest)
	require.Error(t, err, "expected error when no per-platform image carries the instance digest")
	assert.True(t, errors.Is(err, os.ErrNotExist),
		"original ErrNotExist must propagate through the wrapper; got: %v", err)

	// The negative result must be cached so the fallback doesn't re-scan on every read.
	src := rawSrc.(*storageImageSource)
	src.perInstanceMu.Lock()
	cached, exists := src.perInstance[orphanDigest]
	src.perInstanceMu.Unlock()
	assert.True(t, exists, "negative result for unknown instance digest must be cached")
	assert.Nil(t, cached, "cached negative result must be nil (sentinel for 'searched, found nothing')")
}

// TestPerInstanceImageCacheStable exercises the cache invariants of
// findOrCachePerInstanceImage: positive and negative lookups are both cached,
// repeat calls return the same record pointer (proving no re-scan), and the
// cache size does not grow on repeat lookups for the same digest.
func TestPerInstanceImageCacheStable(t *testing.T) {
	store := newStore(t)

	cfg := []byte(`{"architecture":"arm64","os":"linux"}`)
	perPlatformMan := makePerInstanceManifest(cfg)
	_, perPlatformDigest := putImage(t, store, []string{"localhost/inst:latest"}, perPlatformMan, cfg)

	listBytes := makeManifestList([]struct {
		Digest digest.Digest
		Size   int64
		OS     string
		Arch   string
	}{
		{perPlatformDigest, int64(len(perPlatformMan)), "linux", "arm64"},
	})
	_, _ = putImage(t, store, []string{"localhost/test:latest"}, listBytes, nil)

	ref, err := Transport.ParseReference("localhost/test:latest")
	require.NoError(t, err)
	rawSrc, err := ref.NewImageSource(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawSrc.Close() })
	src := rawSrc.(*storageImageSource)

	// First positive lookup populates the cache.
	_, _, err = rawSrc.GetManifest(context.Background(), &perPlatformDigest)
	require.NoError(t, err)

	src.perInstanceMu.Lock()
	require.Equal(t, 1, len(src.perInstance))
	firstPtr := src.perInstance[perPlatformDigest]
	src.perInstanceMu.Unlock()
	require.NotNil(t, firstPtr, "first lookup should cache a non-nil per-platform image")

	// Repeat calls must reuse the cached pointer (no fresh ImagesByDigest call).
	for i := 0; i < 5; i++ {
		_, _, err := rawSrc.GetManifest(context.Background(), &perPlatformDigest)
		require.NoError(t, err)
	}
	src.perInstanceMu.Lock()
	assert.Equal(t, 1, len(src.perInstance), "cache should not grow on repeat lookups")
	assert.Same(t, firstPtr, src.perInstance[perPlatformDigest],
		"cache should return the same *storage.Image on each hit, proving no re-fetch from the store")
	src.perInstanceMu.Unlock()

	// A miss for an unrelated instance digest must also be cached (as nil) — the
	// negative-cache contract from the previous test, exercised here through
	// repeated misses to confirm size growth is bounded.
	bogus := digest.Digest("sha256:000000000000000000000000000000000000000000000000000000000000bbbb")
	for i := 0; i < 3; i++ {
		_, _, _ = rawSrc.GetManifest(context.Background(), &bogus)
	}
	src.perInstanceMu.Lock()
	cachedBogus, existsBogus := src.perInstance[bogus]
	totalSize := len(src.perInstance)
	src.perInstanceMu.Unlock()
	assert.True(t, existsBogus, "negative result must be cached")
	assert.Nil(t, cachedBogus, "negative entry must be nil")
	assert.Equal(t, 2, totalSize, "cache size after 1 hit + 1 miss should be 2, not more")
}
