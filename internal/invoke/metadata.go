package invoke

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Resolved base image digests come from `--metadata-file`, not from progress
// output.
//
// buildx writes provenance into that file as structured data: every image the
// build resolved appears in materials[] as a package URL plus its digest. The
// digest is also visible in a vertex name — "[builder 1/4] FROM
// docker.io/library/alpine:3.20@sha256:d9e8…" — but reading it there means
// string-scraping a human-facing label whose format is not a contract, and it is
// absent entirely when the FROM vertex is deduplicated across stages that share
// a base. The metadata file is the queryable source, so dcd asks for it.
//
// Tier 1 — "the tag moved upstream, nothing you did" — is the single most
// satisfying line dcd prints, and it is worth exactly as much as this digest is
// reliable.

// Metadata is the subset of buildx's metadata file dcd reads.
type Metadata struct {
	Provenance struct {
		Materials []struct {
			URI    string            `json:"uri"`
			Digest map[string]string `json:"digest"`
		} `json:"materials"`
		Invocation struct {
			Environment struct {
				Platform string `json:"platform"`
			} `json:"environment"`
		} `json:"invocation"`
	} `json:"buildx.build.provenance"`
	Ref string `json:"buildx.build.ref"`
}

// ResolvedImage is one base image the build resolved.
type ResolvedImage struct {
	// Ref is the image reference as the Dockerfile wrote it, normalized to
	// name:tag — "alpine:3.20".
	Ref string
	// Digest is the manifest digest the tag resolved to on this run.
	Digest string
	// Platform is the platform the material was resolved for, when stated.
	Platform string
}

// ReadMetadata parses a buildx metadata file.
func ReadMetadata(path string) (*Metadata, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("invoke: read metadata: %w", err)
	}
	var m Metadata
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("invoke: parse metadata: %w", err)
	}
	return &m, nil
}

// Images returns the resolved base images, keyed by reference.
//
// Provenance is unavailable on some drivers and can be switched off with
// --provenance=false, so an empty result is a normal outcome, not an error. It
// means Tier 1 has nothing to compare and must stay silent rather than guess.
func (m *Metadata) Images() map[string]ResolvedImage {
	out := map[string]ResolvedImage{}
	if m == nil {
		return out
	}
	for _, mat := range m.Provenance.Materials {
		img, ok := parsePackageURL(mat.URI)
		if !ok {
			continue
		}
		for alg, hex := range mat.Digest {
			img.Digest = alg + ":" + hex
			break
		}
		if img.Digest == "" {
			continue
		}
		out[img.Ref] = img
	}
	return out
}

// parsePackageURL reads "pkg:docker/alpine@3.20?platform=linux%2Farm64".
//
// The scheme is a package URL, so the version after "@" is the *tag*, not a
// digest, and the platform is percent-encoded in the query. Both details are
// easy to get wrong by splitting on punctuation.
func parsePackageURL(raw string) (ResolvedImage, bool) {
	if !strings.HasPrefix(raw, "pkg:docker/") {
		return ResolvedImage{}, false
	}
	rest := strings.TrimPrefix(raw, "pkg:docker/")

	var query string
	if i := strings.IndexByte(rest, '?'); i >= 0 {
		rest, query = rest[:i], rest[i+1:]
	}

	name, tag := rest, ""
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		name, tag = rest[:i], rest[i+1:]
	}
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	if name == "" {
		return ResolvedImage{}, false
	}

	img := ResolvedImage{Ref: name}
	if tag != "" {
		img.Ref = name + ":" + tag
	}
	if q, err := url.ParseQuery(query); err == nil {
		img.Platform = q.Get("platform")
	}
	return img, true
}

// MatchImage finds the resolved digest for a Dockerfile base reference.
//
// A Dockerfile says "alpine:3.20"; provenance says "alpine:3.20" too, but a
// registry-qualified or library-qualified form appears often enough that an
// exact map lookup misses. Matching is therefore done on the normalized short
// name, and an unmatched reference returns false rather than the wrong digest —
// a base digest attributed to the wrong stage would produce a confident Tier 1
// finding about an image that never moved.
func MatchImage(images map[string]ResolvedImage, ref string) (ResolvedImage, bool) {
	if img, ok := images[ref]; ok {
		return img, true
	}
	want := normalizeRef(ref)
	for _, img := range images {
		if normalizeRef(img.Ref) == want {
			return img, true
		}
	}
	return ResolvedImage{}, false
}

// normalizeRef reduces "docker.io/library/alpine:3.20" and "alpine:3.20" to a
// common form. A reference already pinned by digest keeps the digest, since
// "alpine@sha256:x" and "alpine@sha256:y" are different images.
func normalizeRef(ref string) string {
	r := ref
	for _, prefix := range []string{"docker.io/library/", "index.docker.io/library/", "docker.io/", "index.docker.io/"} {
		r = strings.TrimPrefix(r, prefix)
	}
	if !strings.Contains(r, "@") && !strings.Contains(pathTail(r), ":") {
		r += ":latest"
	}
	return r
}

// pathTail is the last path element, so a port in a registry host is not
// mistaken for a tag separator.
func pathTail(ref string) string {
	if i := strings.LastIndexByte(ref, '/'); i >= 0 {
		return ref[i+1:]
	}
	return ref
}
