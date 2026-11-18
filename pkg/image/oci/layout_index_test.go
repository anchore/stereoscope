package oci

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	v1Types "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anchore/stereoscope/internal/testutil"
	"github.com/anchore/stereoscope/pkg/file"
	"github.com/anchore/stereoscope/pkg/image"
)

// tarDirectory writes the directory as an uncompressed tar, the shape of an oci-archive.
func tarDirectory(t *testing.T, dir string) string {
	t.Helper()

	archivePath := filepath.Join(t.TempDir(), "layout.tar")
	f, err := os.Create(archivePath)
	require.NoError(t, err)
	defer f.Close()

	tw := tar.NewWriter(f)
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		blob, err := os.Open(path)
		if err != nil {
			return err
		}
		defer blob.Close()
		_, err = io.Copy(tw, blob)
		return err
	}))
	require.NoError(t, tw.Close())
	return archivePath
}

// overwriteBlob replaces a blob of the layout, which is written read-only.
func overwriteBlob(t *testing.T, p layout.Path, digest v1.Hash, content []byte) {
	t.Helper()

	blobPath := filepath.Join(string(p), "blobs", digest.Algorithm, digest.Hex)
	require.NoError(t, os.Chmod(blobPath, 0o600))
	require.NoError(t, os.WriteFile(blobPath, content, 0o600))
}

// readdressAsSHA512 stores the index again under its sha512 digest and has index.json name it by that digest.
func readdressAsSHA512(t *testing.T, p layout.Path, index v1.ImageIndex) v1.Hash {
	t.Helper()

	raw, err := index.RawManifest()
	require.NoError(t, err)
	sha256Digest, err := index.Digest()
	require.NoError(t, err)
	sha512Digest := v1.Hash{Algorithm: "sha512", Hex: fmt.Sprintf("%x", sha512.Sum512(raw))}

	blobDir := filepath.Join(string(p), "blobs", "sha512")
	require.NoError(t, os.MkdirAll(blobDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(blobDir, sha512Digest.Hex), raw, 0o600))

	layoutIndexPath := filepath.Join(string(p), "index.json")
	layoutIndex, err := os.ReadFile(layoutIndexPath)
	require.NoError(t, err)
	readdressed := strings.ReplaceAll(string(layoutIndex), sha256Digest.String(), sha512Digest.String())
	require.NotEqual(t, string(layoutIndex), readdressed)
	require.NoError(t, os.WriteFile(layoutIndexPath, []byte(readdressed), 0o600))
	return sha512Digest
}

// unrelatedIndex is an index of one image, for an architecture that is neither the host's nor otherArch.
func unrelatedIndex(t *testing.T) v1.ImageIndex {
	t.Helper()

	arch := "mips64"
	if runtime.GOARCH == arch {
		arch = "riscv64"
	}
	return mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex),
		mutate.IndexAddendum{
			Add:        randomPlatformImage(t, "linux", arch),
			Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}},
		},
	)
}

func Test_LayoutProviders_index(t *testing.T) {
	hostPlatform := v1.Platform{OS: "linux", Architecture: runtime.GOARCH}
	otherPlatform := v1.Platform{OS: "linux", Architecture: otherArch()}

	digestOf := func(t *testing.T, d interface{ Digest() (v1.Hash, error) }) v1.Hash {
		t.Helper()
		h, err := d.Digest()
		require.NoError(t, err)
		return h
	}

	newLayout := func(t *testing.T) layout.Path {
		t.Helper()
		p, err := layout.Write(t.TempDir(), empty.Index)
		require.NoError(t, err)
		return p
	}

	tests := []struct {
		name string
		// setup writes the layout and returns the image that should be selected, along with the index that
		// should be reported for it (nil for none)
		setup func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex)
	}{
		{
			// what `skopeo copy --all` and buildx write for a multi-platform image
			name: "an index nested in the layout index",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index))
				return hostImg, index
			},
		},
		{
			name: "a docker manifest list nested in the layout index",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.DockerManifestList)
				require.NoError(t, p.AppendIndex(index))
				return hostImg, index
			},
		},
		{
			name: "the same nested index under two names",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index, layout.WithAnnotations(map[string]string{"org.opencontainers.image.ref.name": "1.0"})))
				require.NoError(t, p.AppendIndex(index, layout.WithAnnotations(map[string]string{"org.opencontainers.image.ref.name": "latest"})))
				return hostImg, index
			},
		},
		{
			// the index named by the layout is the one a reference would resolve to, not the one below it
			name: "an index nested two deep",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				inner, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				outer := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex), mutate.IndexAddendum{Add: inner})
				require.NoError(t, p.AppendIndex(outer))
				return hostImg, outer
			},
		},
		{
			name: "a single image listed by the layout index",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				hostImg := randomPlatformImage(t, "linux", runtime.GOARCH)
				require.NoError(t, p.AppendImage(hostImg))
				return hostImg, nil
			},
		},
		{
			// the layout index selects the platform here, but it is not an index of this image: it is not
			// content addressed and no registry would serve it
			name: "platform images listed by the layout index itself",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				hostImg := randomPlatformImage(t, "linux", runtime.GOARCH)
				otherImg := randomPlatformImage(t, "linux", otherArch())
				require.NoError(t, p.AppendImage(otherImg, layout.WithPlatform(otherPlatform)))
				require.NoError(t, p.AppendImage(hostImg, layout.WithPlatform(hostPlatform)))
				return hostImg, nil
			},
		},
		{
			name: "an image both nested in an index and listed by the layout index",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index))
				require.NoError(t, p.AppendImage(hostImg, layout.WithPlatform(hostPlatform)))
				return hostImg, nil
			},
		},
		{
			name: "an image shared by two nested indexes",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				second := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex),
					mutate.IndexAddendum{Add: hostImg, Descriptor: v1.Descriptor{Platform: &hostPlatform}})
				require.NoError(t, p.AppendIndex(index))
				require.NoError(t, p.AppendIndex(second))
				return hostImg, nil
			},
		},
		{
			// listed before the index that nests it, where the case above lists it after
			name: "an image listed by the layout index and then nested in an index",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendImage(hostImg, layout.WithPlatform(hostPlatform)))
				require.NoError(t, p.AppendIndex(index))
				return hostImg, nil
			},
		},
		{
			// an index that does not hold the image neither ends the search nor counts as a second answer
			name: "an unrelated nested index listed before and after the image's own",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				unrelated := unrelatedIndex(t)
				require.NoError(t, p.AppendIndex(unrelated))
				require.NoError(t, p.AppendIndex(index))
				require.NoError(t, p.AppendIndex(unrelated))
				return hostImg, index
			},
		},
		{
			name: "the second of two indexes nested in an outer index",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				inner, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				outer := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex),
					mutate.IndexAddendum{Add: unrelatedIndex(t)},
					mutate.IndexAddendum{Add: inner},
				)
				require.NoError(t, p.AppendIndex(outer))
				return hostImg, outer
			},
		},
		{
			// the outer index names the inner one, so an image reached through it is still ambiguous
			name: "an index listed by the layout index and nested in another listed after it",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				inner, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				outer := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex), mutate.IndexAddendum{Add: inner})
				require.NoError(t, p.AppendIndex(inner))
				require.NoError(t, p.AppendIndex(outer))
				return hostImg, nil
			},
		},
		{
			// as above in the other order, where the inner index has been examined by the time it is listed
			name: "an index listed by the layout index and nested in another listed before it",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				inner, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				outer := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex), mutate.IndexAddendum{Add: inner})
				require.NoError(t, p.AppendIndex(outer))
				require.NoError(t, p.AppendIndex(inner))
				return hostImg, nil
			},
		},
		{
			// the config is where the variant comes from, and reporting an index must not disturb it
			name: "a nested index of an image whose config names a variant",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				hostImg := randomPlatformImage(t, "linux", runtime.GOARCH)
				cfg, err := hostImg.ConfigFile()
				require.NoError(t, err)
				cfg.Variant = "v8"
				hostImg, err = mutate.ConfigFile(hostImg, cfg)
				require.NoError(t, err)

				index := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex),
					mutate.IndexAddendum{Add: randomPlatformImage(t, "linux", otherArch()), Descriptor: v1.Descriptor{Platform: &otherPlatform}},
					mutate.IndexAddendum{Add: hostImg, Descriptor: v1.Descriptor{Platform: &hostPlatform}},
				)
				require.NoError(t, p.AppendIndex(index))
				return hostImg, index
			},
		},
		{
			// verified with the algorithm of the digest that names it, and reported by the sha256 of its bytes
			// like every other index
			name: "a nested index named by a sha512 digest",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index))
				readdressAsSHA512(t, p, index)
				return hostImg, index
			},
		},
		{
			name: "a nested index named by a sha512 digest that it does not match",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index))
				sha512Digest := readdressAsSHA512(t, p, index)

				raw, err := index.RawManifest()
				require.NoError(t, err)
				overwriteBlob(t, p, sha512Digest, append(raw, '\n'))
				return hostImg, nil
			},
		},
		{
			// the digest reported is taken from the bytes, so bytes that are not the named index are not reported
			name: "a nested index that does not match its digest",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index))

				raw, err := index.RawManifest()
				require.NoError(t, err)
				overwriteBlob(t, p, digestOf(t, index), append(raw, '\n'))
				return hostImg, nil
			},
		},
		{
			// an index that fails the check does not hold the image as far as the layout can be trusted, which
			// leaves the intact one as the only answer
			name: "an unrelated nested index that does not match its digest beside the image's own",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				unrelated := unrelatedIndex(t)
				require.NoError(t, p.AppendIndex(unrelated))
				require.NoError(t, p.AppendIndex(index))

				raw, err := unrelated.RawManifest()
				require.NoError(t, err)
				overwriteBlob(t, p, digestOf(t, unrelated), append(raw, '\n'))
				return hostImg, index
			},
		},
		{
			// the outer index is intact, but the blob it names as its child is another index. The image that
			// blob leads to is not one the outer index holds, so the outer index is not reported for it.
			name: "an index nested two deep whose inner index does not match its digest",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.ImageIndex) {
				inner, _ := platformIndex(t, v1Types.OCIImageIndex)
				outer := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex), mutate.IndexAddendum{Add: inner})
				require.NoError(t, p.AppendIndex(outer))

				// appending the foreign image is only a way to get its blobs written, so put index.json back
				foreignImg := randomPlatformImage(t, "linux", runtime.GOARCH)
				layoutIndexPath := filepath.Join(string(p), "index.json")
				layoutIndex, err := os.ReadFile(layoutIndexPath)
				require.NoError(t, err)
				require.NoError(t, p.AppendImage(foreignImg))
				require.NoError(t, os.WriteFile(layoutIndexPath, layoutIndex, 0o600))

				replacement := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex),
					mutate.IndexAddendum{Add: foreignImg, Descriptor: v1.Descriptor{Platform: &hostPlatform}})
				raw, err := replacement.RawManifest()
				require.NoError(t, err)
				overwriteBlob(t, p, digestOf(t, inner), raw)
				return foreignImg, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layoutPath := newLayout(t)
			wantImg, wantIndex := tt.setup(t, layoutPath)

			// the subtest's t is handed in, as failing the parent's from the subtest's goroutine is not allowed
			providers := map[string]func(*testing.T, *file.TempDirGenerator) image.Provider{
				"oci-dir": func(_ *testing.T, g *file.TempDirGenerator) image.Provider {
					return NewDirectoryProvider(g, string(layoutPath))
				},
				"oci-archive": func(t *testing.T, g *file.TempDirGenerator) image.Provider {
					return NewArchiveProvider(g, tarDirectory(t, string(layoutPath)))
				},
			}

			for providerName, newProvider := range providers {
				t.Run(providerName, func(t *testing.T) {
					generator := file.NewTempDirGenerator("layout-index")
					t.Cleanup(func() { _ = generator.Cleanup() })

					img, err := newProvider(t, generator).Provide(context.Background())
					require.NoError(t, err)
					require.NotNil(t, img)
					t.Cleanup(func() { _ = img.Cleanup() })

					// the fields that describe the selected image hold what they always have, going by the image
					// as it was built rather than by anything read back from the layout
					wantManifest, err := wantImg.RawManifest()
					require.NoError(t, err)
					wantMediaType, err := wantImg.MediaType()
					require.NoError(t, err)
					wantConfigName, err := wantImg.ConfigName()
					require.NoError(t, err)
					wantConfig, err := wantImg.ConfigFile()
					require.NoError(t, err)

					assert.Equal(t, wantManifest, img.Metadata.RawManifest)
					assert.Equal(t, digestOf(t, wantImg).String(), img.Metadata.ManifestDigest)
					assert.Equal(t, wantMediaType, img.Metadata.MediaType)
					assert.Empty(t, img.Metadata.RepoDigests)
					assert.Equal(t, wantConfigName.String(), img.Metadata.ID)
					assert.Equal(t, "linux", img.Metadata.OS)
					assert.Equal(t, runtime.GOARCH, img.Metadata.Architecture)
					assert.Equal(t, wantConfig.Variant, img.Metadata.Variant)

					if wantIndex == nil {
						assert.Empty(t, img.Metadata.RawIndex)
						assert.Empty(t, img.Metadata.IndexDigest)
						assert.Empty(t, img.Metadata.IndexMediaType)
						return
					}

					wantRawIndex, err := wantIndex.RawManifest()
					require.NoError(t, err)
					wantIndexMediaType, err := wantIndex.MediaType()
					require.NoError(t, err)

					assert.Equal(t, wantRawIndex, img.Metadata.RawIndex)
					assert.Equal(t, digestOf(t, wantIndex).String(), img.Metadata.IndexDigest)
					assert.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256(img.Metadata.RawIndex)), img.Metadata.IndexDigest)
					assert.Equal(t, wantIndexMediaType, img.Metadata.IndexMediaType)
				})
			}
		})
	}
}

func Test_LayoutProviders_index_fixtures(t *testing.T) {
	tests := []struct {
		name            string
		provider        func(*testing.T, *file.TempDirGenerator) image.Provider
		wantIndexDigest string
	}{
		{
			// index.json names one nested index, which holds the amd64 and arm64 images
			name: "oci-dir written by containerd for a multi-platform image",
			provider: func(t *testing.T, g *file.TempDirGenerator) image.Provider {
				return NewDirectoryProvider(g, testutil.GetFixturePath(t, "multiplatform_oci_dir"))
			},
			wantIndexDigest: "sha256:a1a8d08faa5fe3d2ccc0ba54874e39dede9a17120f883c5cb56f2fd9309067c8",
		},
		{
			name: "oci-dir of a single image",
			provider: func(t *testing.T, g *file.TempDirGenerator) image.Provider {
				return NewDirectoryProvider(g, testutil.GetFixturePath(t, "valid_oci_dir"))
			},
		},
		{
			name: "oci-archive of a single image",
			provider: func(t *testing.T, g *file.TempDirGenerator) image.Provider {
				return NewArchiveProvider(g, testutil.GetFixturePath(t, "valid-oci.tar"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantIndexDigest != "" && runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
				t.Skipf("unsupported architecture for test: %s", runtime.GOARCH)
			}
			generator := file.NewTempDirGenerator("layout-index")
			t.Cleanup(func() { _ = generator.Cleanup() })

			img, err := tt.provider(t, generator).Provide(context.Background())
			require.NoError(t, err)
			require.NotNil(t, img)
			t.Cleanup(func() { _ = img.Cleanup() })

			assert.Equal(t, tt.wantIndexDigest, img.Metadata.IndexDigest)
			if tt.wantIndexDigest == "" {
				assert.Empty(t, img.Metadata.RawIndex)
				assert.Empty(t, img.Metadata.IndexMediaType)
				return
			}
			assert.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256(img.Metadata.RawIndex)), img.Metadata.IndexDigest)
			assert.Equal(t, v1Types.OCIImageIndex, img.Metadata.IndexMediaType)
		})
	}
}

// Test_layoutImageIndex_readsEachIndexOnce pins the cost of the lookup to the number of distinct indexes in the
// layout. Reading through v1.ImageIndex.ImageIndex instead parses the whole parent for every entry, and
// following every entry or path reads the same index again each time.
func Test_layoutImageIndex_readsEachIndexOnce(t *testing.T) {
	const entries = 200

	hostPlatform := v1.Platform{OS: "linux", Architecture: runtime.GOARCH}
	otherPlatform := v1.Platform{OS: "linux", Architecture: otherArch()}
	refName := func(i int) layout.Option {
		return layout.WithAnnotations(map[string]string{"org.opencontainers.image.ref.name": fmt.Sprintf("v%d", i)})
	}

	tests := []struct {
		name string
		// setup writes the layout and returns the selected image, the digest of the index that should be
		// reported for it and the number of distinct indexes the lookup has to read
		setup func(t *testing.T, p layout.Path) (v1.Image, v1.Hash, int)
	}{
		{
			name: "one index under many names",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.Hash, int) {
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				for i := 0; i < entries; i++ {
					require.NoError(t, p.AppendIndex(index, refName(i)))
				}
				digest, err := index.Digest()
				require.NoError(t, err)
				return hostImg, digest, 1
			},
		},
		{
			name: "many distinct indexes with the image in the last",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.Hash, int) {
				hostImg := randomPlatformImage(t, "linux", runtime.GOARCH)
				otherImg := randomPlatformImage(t, "linux", otherArch())
				var digest v1.Hash
				for i := 0; i < entries; i++ {
					// the annotation is what makes each index a different document
					addenda := []mutate.IndexAddendum{{
						Add:        otherImg,
						Descriptor: v1.Descriptor{Platform: &otherPlatform, Annotations: map[string]string{"n": fmt.Sprint(i)}},
					}}
					if i == entries-1 {
						addenda = append(addenda, mutate.IndexAddendum{Add: hostImg, Descriptor: v1.Descriptor{Platform: &hostPlatform}})
					}
					index := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, v1Types.OCIImageIndex), addenda...)
					require.NoError(t, p.AppendIndex(index, refName(i)))

					var err error
					digest, err = index.Digest()
					require.NoError(t, err)
				}
				return hostImg, digest, entries
			},
		},
		{
			// every level names the level below twice, so there are 2^depth paths to the index at the bottom.
			// It does not hold the image, which leaves no path that ends the search early.
			name: "an index reachable by many paths",
			setup: func(t *testing.T, p layout.Path) (v1.Image, v1.Hash, int) {
				const depth = 12

				bottom := unrelatedIndex(t)
				require.NoError(t, p.AppendIndex(bottom))
				index, hostImg := platformIndex(t, v1Types.OCIImageIndex)
				require.NoError(t, p.AppendIndex(index))

				layoutIndex, err := p.ImageIndex()
				require.NoError(t, err)
				layoutManifest, err := layoutIndex.IndexManifest()
				require.NoError(t, err)
				require.Len(t, layoutManifest.Manifests, 2)

				top := layoutManifest.Manifests[0]
				for i := 0; i < depth; i++ {
					raw, err := json.Marshal(v1.IndexManifest{
						SchemaVersion: 2,
						MediaType:     v1Types.OCIImageIndex,
						Manifests:     []v1.Descriptor{top, top},
					})
					require.NoError(t, err)
					top = v1.Descriptor{
						MediaType: v1Types.OCIImageIndex,
						Size:      int64(len(raw)),
						Digest:    v1.Hash{Algorithm: "sha256", Hex: fmt.Sprintf("%x", sha256.Sum256(raw))},
					}
					require.NoError(t, os.WriteFile(filepath.Join(string(p), "blobs", "sha256", top.Digest.Hex), raw, 0o600))
				}

				layoutManifest.Manifests[0] = top
				raw, err := json.Marshal(layoutManifest)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(string(p), "index.json"), raw, 0o600))

				digest, err := index.Digest()
				require.NoError(t, err)
				return hostImg, digest, depth + 2
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layoutPath, err := layout.Write(t.TempDir(), empty.Index)
			require.NoError(t, err)
			selectedImg, wantDigest, wantReads := tt.setup(t, layoutPath)

			selected, err := selectedImg.Digest()
			require.NoError(t, err)
			layoutIndex, err := layoutPath.ImageIndex()
			require.NoError(t, err)

			reads := map[v1.Hash]int{}
			readBlob := func(digest v1.Hash) ([]byte, error) {
				reads[digest]++
				return layoutPath.Bytes(digest)
			}

			raw, mediaType, ok := layoutImageIndex(layoutIndex, readBlob, selected)
			require.True(t, ok)
			assert.Equal(t, wantDigest.String(), fmt.Sprintf("sha256:%x", sha256.Sum256(raw)))
			assert.Equal(t, v1Types.OCIImageIndex, mediaType)

			assert.Len(t, reads, wantReads)
			for digest, count := range reads {
				assert.Equal(t, 1, count, "index %s was read more than once", digest)
			}
		})
	}
}
