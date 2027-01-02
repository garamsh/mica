// Package signatures checks the images of a Sandbox against the trust policy
// of one host, as the image webhook of a cluster does (ADR 0149).
package signatures

import (
	"context"
	"errors"
	"fmt"
	"time"

	"oras.land/oras-go/v2/errdef"
	"sigs.k8s.io/agent-sandbox/api/v1beta1"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/admission"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// longest is the time the registries have for the images of one Sandbox.
const longest = 10 * time.Second

// Registry reads the signatures that refer to an image's digest.
type Registry interface {
	Signatures(ctx context.Context, repository string, d trust.Digest) ([]trust.Signature, error)
}

// Checker refuses an image that no trusted signer signed.
type Checker struct {
	policy   trust.Policy
	required bool
	registry Registry
}

// NewChecker answers the Checker of a policy.
func NewChecker(spec workspaceapi.TrustPolicySpec, registry Registry) (*Checker, error) {
	policy, err := trust.NewPolicy(spec)
	if err != nil {
		return nil, fmt.Errorf("the trust policy: %w", err)
	}
	return &Checker{policy: policy, required: spec.RequireSignature, registry: registry}, nil
}

// Check answers the images of a Sandbox that passed admission.Check which the
// policy refuses, or an error when a registry did not say. One that requires
// no signature refuses none, and no registry is asked.
func (c *Checker) Check(ctx context.Context, sandbox *v1beta1.Sandbox) ([]admission.Refusal, error) {
	if !c.required {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, longest)
	defer cancel()
	verdicts := map[string]string{}
	var refusals []admission.Refusal
	for _, image := range admission.Images(sandbox) {
		reason, read := verdicts[image.Reference]
		if !read {
			var err error
			if reason, err = c.verify(ctx, image.Reference); err != nil {
				return nil, fmt.Errorf("%s: %w", image.Field, err)
			}
			verdicts[image.Reference] = reason
		}
		if reason != "" {
			refusals = append(refusals, admission.Refusal{Field: image.Field, Reason: reason})
		}
	}
	return refusals, nil
}

// verify answers why the image is refused, empty when it is not.
func (c *Checker) verify(ctx context.Context, image string) (string, error) {
	repository, digest, err := node.SplitImage(image)
	if err != nil {
		return err.Error(), nil
	}
	subject, err := trust.ParseDigest(digest)
	if err != nil {
		return err.Error(), nil
	}
	signatures, err := c.registry.Signatures(ctx, repository, subject)
	switch {
	case errors.Is(err, errdef.ErrInvalidReference):
		return "a signature is required, and the image does not name its registry", nil
	case errors.Is(err, errdef.ErrNotFound):
		return "a signature is required, and the registry has no such image", nil
	case err != nil:
		return "", fmt.Errorf("read the signatures of %s: %w", image, err)
	}
	switch verdict := c.policy.Verify(subject, signatures, time.Now()); {
	case verdict.Allowed:
		return "", nil
	case verdict.Outcome == trust.Unsigned:
		return "a signature is required, and the image has none", nil
	default:
		return fmt.Sprintf("a signature is required, and no trusted signer signed the image: %v", verdict.Reason), nil
	}
}
