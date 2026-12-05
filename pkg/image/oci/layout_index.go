package oci

import (
	"bytes"
	"encoding/hex"
	"fmt"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	v1Types "github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/anchore/stereoscope/internal/log"
)

// layoutImageIndex returns the image index that the selected image belongs to within an OCI layout, if there
// is exactly one answer.
//
// The index.json at the root of a layout is not that index. It is the layout's table of contents: it is not
// content addressed, a registry never serves it, and it may list unrelated images side by side, so its digest
// identifies nothing. A multi-platform image is instead an index stored as a blob and referenced from
// index.json (as written by `crane pull --format=oci`, `skopeo copy --all` or `docker buildx build -o type=oci`).
// That nested index is reported, taken from the entry in index.json rather than from an index nested further
// down, since that entry is what a reference into the layout names.
//
// The index is reported as the layout stores it. That is the index a registry served for the same image only
// if the tool that wrote the layout preserved digests: `crane pull --format=oci` does, while `skopeo copy --all`
// converts Docker schema 2 children to OCI manifests, which changes their digests and so the index.
//
// Nothing is reported when the image is listed in index.json directly, or is reachable through more than one
// nested index, since the layout does not say which of them the image was meant to be selected from.
//
// A layout blob is not verified when it is read, so every index on the way down to the image is checked
// against the digest of the descriptor that names it, using that descriptor's algorithm. An index that does not
// match is not the index its parent names, and is treated as not holding the image.
//
// Index blobs are read through readBlob (layout.Path.Bytes) rather than v1.ImageIndex.ImageIndex, which
// unmarshals the whole parent index again on every call. Each distinct index is read and parsed once, however
// many entries or paths lead to it.
func layoutImageIndex(layoutIndex v1.ImageIndex, readBlob func(v1.Hash) ([]byte, error), selected v1.Hash) ([]byte, v1Types.MediaType, bool) {
	indexManifest, err := layoutIndex.IndexManifest()
	if err != nil {
		return nil, "", false
	}

	for _, desc := range indexManifest.Manifests {
		if desc.MediaType.IsImage() && desc.Digest == selected {
			log.WithFields("image", selected.String()).
				Trace("no index reported for image: the OCI layout index.json lists it directly")
			return nil, "", false
		}
	}

	search := nestedIndexSearch{
		readBlob: readBlob,
		selected: selected,
		examined: make(map[v1.Hash][]byte),
	}
	// mismatches are worth a line whatever the outcome, as they say the layout was altered or is corrupt
	defer search.logMismatches()

	var found *v1.Descriptor
	var raw []byte
	// the same index is commonly listed under several names (one entry per tag), which is not ambiguity
	considered := make(map[v1.Hash]struct{})
	for i := range indexManifest.Manifests {
		desc := &indexManifest.Manifests[i]
		if !desc.MediaType.IsIndex() {
			continue
		}
		if _, ok := considered[desc.Digest]; ok {
			continue
		}
		considered[desc.Digest] = struct{}{}

		holding, err := search.indexHolding(desc.Digest)
		if err != nil {
			log.WithFields("image", selected.String(), "index", desc.Digest.String(), "error", err).
				Debug("no index reported for image: unable to read a nested index in the OCI layout")
			return nil, "", false
		}
		if holding == nil {
			continue
		}
		if found != nil {
			log.WithFields("image", selected.String(), "indexes", []string{found.Digest.String(), desc.Digest.String()}).
				Debug("no index reported for image: more than one nested index in the OCI layout holds it")
			return nil, "", false
		}
		found, raw = desc, holding
	}
	if found == nil {
		log.WithFields("image", selected.String()).
			Trace("no index reported for image: no nested index in the OCI layout holds it")
		return nil, "", false
	}

	return raw, found.MediaType, true
}

// nestedIndexSearch looks for the selected image below the indexes of a layout, remembering each index it has
// examined. Without that an index listed under many names, or reachable by many paths, is read and parsed
// once per name or path, which a layout can make arbitrarily expensive.
type nestedIndexSearch struct {
	readBlob func(v1.Hash) ([]byte, error)
	selected v1.Hash
	// examined maps the digest naming an index to its bytes if the index holds the selected image at any
	// depth, and to nil if it does not
	examined map[v1.Hash][]byte
	// mismatched describes each index blob that was not the content its digest names
	mismatched []string
}

// indexHolding returns the bytes of the index named by the digest if they match that digest and the index
// holds the selected image at any depth, and nil otherwise.
func (s *nestedIndexSearch) indexHolding(digest v1.Hash) ([]byte, error) {
	if raw, ok := s.examined[digest]; ok {
		return raw, nil
	}
	// recorded before descending so that no index is entered twice. Verified content cannot refer to itself,
	// but this keeps the walk finite without relying on that.
	s.examined[digest] = nil

	raw, err := s.readBlob(digest)
	if err != nil {
		return nil, err
	}

	// the algorithm is the descriptor's, as a blob named by a sha512 digest can never equal a sha256 one
	hasher, err := v1.Hasher(digest.Algorithm)
	if err != nil {
		return nil, err
	}
	hasher.Write(raw)
	if computed := hex.EncodeToString(hasher.Sum(nil)); computed != digest.Hex {
		s.mismatched = append(s.mismatched, fmt.Sprintf("expected=%s computed=%s:%s", digest.String(), digest.Algorithm, computed))
		return nil, nil
	}

	indexManifest, err := v1.ParseIndexManifest(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	for _, desc := range indexManifest.Manifests {
		switch {
		case desc.MediaType.IsImage():
			if desc.Digest == s.selected {
				s.examined[digest] = raw
				return raw, nil
			}
		case desc.MediaType.IsIndex():
			nested, err := s.indexHolding(desc.Digest)
			if err != nil {
				return nil, err
			}
			if nested != nil {
				s.examined[digest] = raw
				return raw, nil
			}
		}
	}
	return nil, nil
}

func (s *nestedIndexSearch) logMismatches() {
	if len(s.mismatched) == 0 {
		return
	}
	log.WithFields("image", s.selected.String(), "indexes", s.mismatched).
		Debug("nested index in OCI layout does not match the digest that names it, so is not taken to hold the image")
}
