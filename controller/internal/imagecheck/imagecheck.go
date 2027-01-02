// Package imagecheck decides what mica-controller does with the images of a Pod of a MICA
// RuntimeClass (ADR 0118 item 15, ADR 0149): it resolves each image to the digest of its manifest
// in the registry, with the Pod's pull secrets, checks the cosign and Notation signatures referring
// to that digest against the cluster's TrustPolicy through lib/trust, and finds the SBOM referring
// to it. The webhooks turn its Report into a patch and a refusal.
package imagecheck

import (
	"fmt"

	"github.com/garamsh/mica/lib/trust"
)

// Image is one image a Pod names: a container's or an image volume's.
type Image struct {
	// Path is the image's field path, spec.containers[0].image.
	Path string
	// Container is the container's name; empty for an image volume's.
	Container string
	// Volume is the image volume's name; empty for a container's.
	Volume string
	// Name is the image as the Pod names it.
	Name string
}

// Artifact is what the registry holds for an image: the digest its reference resolves to, the
// signatures referring to that digest, and the SBOM referring to it.
type Artifact struct {
	// Digest is the manifest's, or the index's, sha256 digest.
	Digest string
	// Signatures are the signature blobs of every referrer of a signature artifact type.
	Signatures []trust.Signature
	// SBOM is the reference, repository@digest, of the first SBOM referrer by digest; empty when
	// none refers to the image.
	SBOM string
}

// Result is the check of one image.
type Result struct {
	Image
	// Reference is the image's name parsed; zero when Err says it could not be.
	Reference Reference
	// Artifact is what the registry held; zero when the registry was not read or failed.
	Artifact Artifact
	// Verdict is lib/trust's over the artifact's digest; zero when Err is set.
	Verdict trust.Verdict
	// Err is why the image was not checked: a name that is not an image reference, a pull secret
	// that could not be read, the registry failing, the check running out of time, or a
	// TrustPolicy whose signers cannot be read. It holds no credential.
	Err error
}

// Verified reports whether a trusted signer signed the image's digest.
func (r Result) Verified() bool {
	return r.Err == nil && r.Verdict.Outcome == trust.Verified
}

// Pinned is the image with the digest the check verified, which the Pod is changed to run; empty
// when the image is not verified or already names that digest alone.
func (r Result) Pinned() string {
	if !r.Verified() || r.Reference.Digest != "" {
		return ""
	}
	return r.Reference.Pinned(r.Artifact.Digest)
}

// Refusal says why the image is refused when the TrustPolicy requires a signature, and is empty
// when it is not. A tag is refused even when its digest is verified, because the tag can move
// between this check and the pull.
func (r Result) Refusal() string {
	switch {
	case r.Err != nil:
		return fmt.Sprintf("%s: the image could not be checked: %v", r.Path, r.Err)
	case r.Verdict.Outcome == trust.Unsigned:
		return fmt.Sprintf("%s: no signature refers to %s", r.Path, r.Artifact.Digest)
	case r.Verdict.Outcome == trust.Untrusted:
		return fmt.Sprintf("%s: no trusted signer signed %s: %v", r.Path, r.Artifact.Digest, r.Verdict.Reason)
	case r.Reference.Digest == "":
		return fmt.Sprintf("%s: the image names no digest; it runs as %s", r.Path, r.Pinned())
	default:
		return ""
	}
}

// Report is the check of a Pod's images against the cluster's TrustPolicy.
type Report struct {
	// Required is the TrustPolicy's requireSignature.
	Required bool
	// PolicyPresent is false when the cluster has no TrustPolicy, so nothing is trusted.
	PolicyPresent bool
	Results       []Result
}

// Refusals is one message per image the TrustPolicy refuses, none when it requires no signature.
func (r Report) Refusals() []string {
	if !r.Required {
		return nil
	}
	var out []string
	for _, res := range r.Results {
		if msg := res.Refusal(); msg != "" {
			out = append(out, msg)
		}
	}
	return out
}

// Warnings is one message per image that is not verified while the TrustPolicy requires no
// signature, so an operator sees what turning the requirement on would refuse (ADR 0149
// Consequences). A cluster with no TrustPolicy gets none.
func (r Report) Warnings() []string {
	if r.Required || !r.PolicyPresent {
		return nil
	}
	var out []string
	for _, res := range r.Results {
		switch {
		case res.Err != nil:
			out = append(out, fmt.Sprintf("%s: the image could not be checked: %v", res.Path, res.Err))
		case !res.Verified():
			out = append(out, fmt.Sprintf("%s: %s is %s", res.Path, res.Artifact.Digest, res.Verdict.Outcome))
		}
	}
	return out
}
