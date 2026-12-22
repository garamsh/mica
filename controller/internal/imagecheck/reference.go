package imagecheck

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/garamsh/mica/lib/trust"
)

// Reference is a container image's name as Kubernetes and containerd read it: a registry host, a
// repository path in it, and a tag, a digest or both, the digest winning.
type Reference struct {
	// Registry is the registry's host, with its port when it has one; docker.io for a name that
	// names none.
	Registry string
	// Repository is the path in the registry, library/<name> for a one-part name on docker.io.
	Repository string
	// Tag is empty when the name has only a digest.
	Tag string
	// Digest is empty when the name has only a tag.
	Digest string
	// name is the image as the Pod wrote it, without its digest.
	name string
}

var (
	repositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	tagPattern        = regexp.MustCompile(`^\w[\w.-]{0,127}$`)
	hostPattern       = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9.-]*[a-zA-Z0-9])?(?::[0-9]+)?$|^\[[0-9a-fA-F:]+\](?::[0-9]+)?$`)
)

// ParseReference reads image the way containerd normalizes a Pod's image: a first part with a dot
// or a colon, or localhost, is a registry host, any other name is on docker.io, a one-part name
// there is under library/, and a name with neither a tag nor a digest is tagged latest. A digest is
// sha256 only, the one algorithm lib/trust reads.
func ParseReference(image string) (Reference, error) {
	name, digest, hasDigest := strings.Cut(image, "@")
	ref := Reference{name: name}
	if hasDigest {
		d, err := trust.ParseDigest(digest)
		if err != nil {
			return Reference{}, fmt.Errorf("image %q: %w", image, err)
		}
		ref.Digest = d.String()
	}
	path := name
	if slash := strings.LastIndex(name, "/"); strings.LastIndex(name, ":") > slash {
		colon := strings.LastIndex(name, ":")
		path, ref.Tag = name[:colon], name[colon+1:]
		if !tagPattern.MatchString(ref.Tag) {
			return Reference{}, fmt.Errorf("image %q: tag %q is not a tag", image, ref.Tag)
		}
	}
	first, rest, hasRest := strings.Cut(path, "/")
	if hasRest && (strings.ContainsAny(first, ".:") || first == "localhost") {
		if !hostPattern.MatchString(first) {
			return Reference{}, fmt.Errorf("image %q: %q is not a registry host", image, first)
		}
		ref.Registry, ref.Repository = first, rest
	} else {
		ref.Registry, ref.Repository = "docker.io", path
		if !hasRest {
			ref.Repository = "library/" + path
		}
	}
	if !repositoryPattern.MatchString(ref.Repository) {
		return Reference{}, fmt.Errorf("image %q: %q is not a repository name", image, ref.Repository)
	}
	if ref.Tag == "" && ref.Digest == "" {
		ref.Tag = "latest"
	}
	return ref, nil
}

// String is the reference with its registry and repository spelled out, and its digest when it
// has one, else its tag.
func (r Reference) String() string {
	if r.Digest != "" {
		return r.Registry + "/" + r.Repository + "@" + r.Digest
	}
	return r.Registry + "/" + r.Repository + ":" + r.Tag
}

// Pinned is the image as the Pod wrote it, tag kept, with digest after it: what the Pod runs once
// the webhook has replaced a tag by the digest it verified.
func (r Reference) Pinned(digest string) string {
	return r.name + "@" + digest
}
