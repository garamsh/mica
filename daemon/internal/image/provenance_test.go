package image_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/image"
	"github.com/garamsh/mvmd/daemon/internal/machine"
)

var orgCredential = image.RegistryCredential{Username: "org", Password: "org-password"}

func withCredential(c image.RegistryCredential) context.Context {
	return image.WithRegistryCredentials(context.Background(), image.RegistryCredentials{"registry.example": c})
}

// A pull joins a running pull of the digest only when it brings the same
// credentials: the other waits, and its credentials are then checked against
// the image the first made present.
func TestPull_OnlyAPullWithTheSameCredentialsJoins(t *testing.T) {
	r := newRig(t)
	r.registry.RequireCredential("registry.example", orgCredential)
	ref := r.add("one")
	entered, release := r.conv.Hold("convert")

	first := make(chan error, 1)
	go func() { first <- r.svc.Pull(withCredential(orgCredential), ref) }()
	<-entered

	none, other, same := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { none <- r.pull(ref) }()
	go func() {
		other <- r.svc.Pull(withCredential(image.RegistryCredential{Username: "org", Password: "other"}), ref)
	}()
	select {
	case <-r.joined:
		t.Fatal("a pull with other credentials joined the pull in flight")
	case <-time.After(200 * time.Millisecond):
	}
	go func() { same <- r.svc.Pull(withCredential(orgCredential), ref) }()
	r.awaitJoined(t, 1)
	release()

	require.NoError(t, <-first)
	require.NoError(t, <-same)
	require.Error(t, <-none, "a pull with no credentials does not take the outcome of one with them")
	require.Error(t, <-other, "nor does one with other credentials")
	assert.Equal(t, 1, r.calls("stage"), "the image was pulled once")
	assert.Equal(t, 2, r.calls("check"), "each of the two that waited was checked with its own credentials")
}

// An image pulled with credentials is not handed to a pull that brings none or
// other credentials until the registry shows its credentials read the image.
func TestPull_ImagePulledWithCredentialsIsCheckedForAnotherPull(t *testing.T) {
	r := newRig(t)
	r.registry.RequireCredential("registry.example", orgCredential)
	ref := r.add("one")
	require.NoError(t, r.svc.Pull(withCredential(orgCredential), ref))
	require.Equal(t, 0, r.calls("check"), "control: the pull that made the image was not checked")

	err := r.pull(ref)
	require.Error(t, err)
	var merr *machine.Error
	require.ErrorAs(t, err, &merr)
	assert.Equal(t, machine.ErrFailed, merr.Kind)
	assert.Equal(t, 1, r.calls("check"))
	assert.Equal(t, 1, r.calls("stage"), "the refusal did not pull the image again")

	require.Error(t, r.svc.Pull(withCredential(image.RegistryCredential{Username: "org", Password: "other"}), ref))
	assert.Equal(t, 2, r.calls("check"), "a refusal is not recorded")

	require.NoError(t, r.svc.Pull(withCredential(orgCredential), ref), "the credentials the image came with")
	assert.Equal(t, 2, r.calls("check"), "they need no check")
}

// An image that came without credentials of the pull's own needs no check.
func TestPull_ImagePulledAnonymouslyIsNotChecked(t *testing.T) {
	r := newRig(t)
	ref := r.add("one")
	require.NoError(t, r.pull(ref))
	require.NoError(t, r.svc.Pull(withCredential(orgCredential), ref))
	require.NoError(t, r.pull(ref))
	assert.Equal(t, 0, r.calls("check"))
}

// A credential the registry accepts for an image on the node is recorded, so
// the registry is asked once.
func TestPull_AcceptedCredentialIsRecorded(t *testing.T) {
	r := newRig(t)
	ref := r.add("one")
	// Pulled with a credential the registry does not ask for, and another
	// credential then passes the check.
	require.NoError(t, r.svc.Pull(withCredential(image.RegistryCredential{Username: "a", Password: "a"}), ref))
	require.NoError(t, r.svc.Pull(withCredential(orgCredential), ref))
	require.NoError(t, r.svc.Pull(withCredential(orgCredential), ref))
	assert.Equal(t, 1, r.calls("check"))
	require.NoError(t, r.pull(ref), "no credentials: the registry lets the node read it")
	assert.Equal(t, 2, r.calls("check"))
	require.NoError(t, r.pull(ref))
	assert.Equal(t, 2, r.calls("check"), "the image is public once the registry allowed an anonymous pull")
}

// A pull that cannot record how it pulled the image does not publish it.
func TestPull_FailedRecordFailsBeforePublish(t *testing.T) {
	r := newRig(t, image.WithProvenance(failingProvenance{}))
	ref := r.add("one")
	require.Error(t, r.pull(ref))
	assert.Equal(t, 0, r.calls("publish"))
}

type failingProvenance struct{}

func (failingProvenance) Key(h string) string { return h }
func (failingProvenance) Get(context.Context, machine.ImageDigest) (image.Pulled, error) {
	return image.Pulled{Public: true}, nil
}
func (failingProvenance) Put(context.Context, machine.ImageDigest, image.Pulled) error {
	return assert.AnError
}
func (failingProvenance) Forget(context.Context, func(machine.ImageDigest) bool) error { return nil }
