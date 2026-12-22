package imagecheck

import (
	"context"
	"fmt"
	"time"

	"github.com/garamsh/mvmd/lib/trust"
)

// Checker checks a Pod's images against the cluster's TrustPolicy.
type Checker struct {
	policies PolicyReader
	secrets  SecretReader
	registry Registry
	timeout  time.Duration
	now      func() time.Time
}

// NewChecker returns a Checker that reads the TrustPolicy through policies, a Pod's pull secrets
// through secrets and its images through registry, giving up on the registry after timeout, which
// stays below the webhook registration's timeoutSeconds so the answer is the Checker's and not the
// API server's. now is the time a Notation certificate chain is checked at.
func NewChecker(policies PolicyReader, secrets SecretReader, registry Registry, timeout time.Duration, now func() time.Time) Checker {
	return Checker{policies: policies, secrets: secrets, registry: registry, timeout: timeout, now: now}
}

// Check resolves and verifies images, the images of a Pod in namespace that names the pull
// secrets pullSecrets. An image that could not be checked has its Result's Err set; Check fails
// only when the TrustPolicy cannot be read, so whether a signature is required is unknown.
func (c Checker) Check(ctx context.Context, namespace string, pullSecrets []string, images []Image) (Report, error) {
	spec, found, err := c.policies.ReadTrustPolicy(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("read the TrustPolicy: %w", err)
	}
	// A policy whose signers cannot be read still says whether a signature is required, so it
	// verifies no image and refuses only what it requires (ADR 0149 item 6).
	policy, policyErr := trust.NewPolicy(spec)
	if policyErr != nil {
		policyErr = fmt.Errorf("the TrustPolicy's signers cannot be read: %w", policyErr)
	}
	report := Report{Required: spec.RequireSignature, PolicyPresent: found, Results: make([]Result, len(images))}
	if len(images) == 0 {
		return report, nil
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var creds Credentials
	credsErr := c.readCredentials(ctx, namespace, pullSecrets, &creds)
	// One image named by several containers is checked once.
	checked := map[string]Result{}
	for i, img := range images {
		res := Result{Image: img}
		if done, ok := checked[img.Name]; ok {
			done.Image = img
			report.Results[i] = done
			continue
		}
		res.Reference, res.Err = ParseReference(img.Name)
		if res.Err == nil && credsErr != nil {
			res.Err = credsErr
		}
		if res.Err == nil {
			res.Artifact, res.Err = c.inspect(ctx, res.Reference, creds)
		}
		if res.Err == nil {
			res.Err = policyErr
		}
		if res.Err == nil {
			res.Verdict = c.verify(policy, res.Artifact)
		}
		checked[img.Name] = res
		report.Results[i] = res
	}
	return report, nil
}

func (c Checker) readCredentials(ctx context.Context, namespace string, names []string, creds *Credentials) error {
	if len(names) == 0 {
		return nil
	}
	secrets, err := c.secrets.ReadPullSecrets(ctx, namespace, names)
	if err != nil {
		return fmt.Errorf("read the pull secrets: %w", err)
	}
	for _, s := range secrets {
		if err := creds.Add(s); err != nil {
			return err
		}
	}
	return nil
}

// inspect reads the image's artifact, refusing a registry that resolves a digest reference to
// another digest.
func (c Checker) inspect(ctx context.Context, ref Reference, creds Credentials) (Artifact, error) {
	a, err := c.registry.Inspect(ctx, ref, creds)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Artifact{}, fmt.Errorf("%s: the check ran out of time after %s: %w", ref, c.timeout, err)
		}
		return Artifact{}, fmt.Errorf("%s: %w", ref, err)
	}
	if ref.Digest != "" && a.Digest != ref.Digest {
		return Artifact{}, fmt.Errorf("%s: the registry answered %s", ref, a.Digest)
	}
	return a, nil
}

func (c Checker) verify(policy trust.Policy, a Artifact) trust.Verdict {
	subject, err := trust.ParseDigest(a.Digest)
	if err != nil {
		// The registry gave a digest of another algorithm; nothing can be verified over it.
		return trust.Verdict{Outcome: trust.Untrusted, Reason: err}
	}
	return policy.Verify(subject, a.Signatures, c.now())
}
