package image

import (
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	v1Types "github.com/google/go-containerregistry/pkg/v1/types"
)

// Metadata represents container image metadata.
type Metadata struct {
	// ID is the sha256 of this image config json (not manifest)
	ID string
	// Size in bytes of all the image layer content sizes (does not include config / manifest / index metadata sizes)
	Size      int64
	Config    v1.ConfigFile
	MediaType v1Types.MediaType
	// --- below fields are optional metadata
	Tags           []name.Tag
	RawManifest    []byte
	ManifestDigest string
	RawConfig      []byte
	RepoDigests    []string
	Architecture   string
	Variant        string
	OS             string
	// --- below fields are only set when the image was selected from an image index (a manifest list). The zero
	// values mean the source was not resolved through an index, or that the provider cannot tell.

	// RawIndex is the index byte for byte as the source held it: the body a registry served, or the blob stored
	// in an OCI layout. The index in a layout is the one a registry served for the same image only if the tool
	// that wrote the layout preserved digests, which a tool that converts manifests on the way in does not.
	RawIndex []byte
	// IndexDigest is the digest of the index, where ManifestDigest is that of the image selected from it. It is
	// always the sha256 of RawIndex, the convention WithManifest follows for ManifestDigest, so it is not the
	// digest the source used when it addressed the index by another algorithm (a sha512 reference or
	// descriptor). For a registry that digest remains in RepoDigests.
	IndexDigest string
	// IndexMediaType is the media type the source gave for the index, where MediaType is that of the image
	// selected from it. It may be empty, so test IndexDigest to tell whether an index was recorded.
	IndexMediaType v1Types.MediaType
}

// readImageMetadata extracts the most pertinent information from the underlying image tar.
func readImageMetadata(img v1.Image) (Metadata, error) {
	id, err := img.ConfigName()
	if err != nil {
		return Metadata{}, err
	}

	config, err := img.ConfigFile()
	if err != nil {
		return Metadata{}, err
	}

	mediaType, err := img.MediaType()
	if err != nil {
		return Metadata{}, err
	}

	rawConfig, err := img.RawConfigFile()
	if err != nil {
		return Metadata{}, err
	}

	return Metadata{
		ID:        id.String(),
		Config:    *config,
		MediaType: mediaType,
		RawConfig: rawConfig,
		// the config is the authoritative source for what the image actually is. Providers may still
		// override these with AdditionalMetadata, which is applied after this (see Image.Read).
		OS:           config.OS,
		Architecture: config.Architecture,
		Variant:      config.Variant,
	}, nil
}
