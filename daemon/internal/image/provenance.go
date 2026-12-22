package image

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// MaxPulledHashes bounds the credential hashes kept for one image. The oldest
// is dropped past it, and a pull that brings it again is checked again.
const MaxPulledHashes = 64

// Pulled is how the node came by an image: without credentials of the pull's
// own, or with the credentials whose hashes are listed.
type Pulled struct {
	// Public is true when the image came anonymously or with the node's own
	// credentials. Any pull may then use it without a check.
	Public bool
	// Hashes are the hashes of the credentials a pull brought that the
	// registry accepted for the image.
	Hashes []string
}

// Provenance records, per image, what the pulls that made it present were
// accepted with (KEP-2535). An image with no record is Public: images listed
// before the record existed were pulled before a call could bring
// credentials.
type Provenance interface {
	// Key turns a credential hash into what the record holds and compares:
	// a record kept on disk keys it with a secret of the node's, so a leaked
	// record cannot be checked against guessed passwords.
	Key(hash string) string
	// Get returns the record of the image, and Public when there is none.
	Get(ctx context.Context, digest machine.ImageDigest) (Pulled, error)
	// Put replaces the image's record.
	Put(ctx context.Context, digest machine.ImageDigest, pulled Pulled) error
	// Forget removes the record of every image gone reports. No pull may run
	// beside it: a record is put before its image is published.
	Forget(ctx context.Context, gone func(machine.ImageDigest) bool) error
}

// WithProvenance sets where the service keeps the record of how each image was
// pulled. The default keeps it in memory.
func WithProvenance(p Provenance) Option {
	return func(s *service) { s.provenance = p }
}

// memoryProvenance is the default Provenance.
type memoryProvenance struct {
	mu sync.Mutex
	m  map[machine.ImageDigest]Pulled
}

func (p *memoryProvenance) Key(hash string) string { return hash }

func (p *memoryProvenance) Get(_ context.Context, d machine.ImageDigest) (Pulled, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	got, ok := p.m[d]
	if !ok {
		return Pulled{Public: true}, nil
	}
	got.Hashes = slices.Clone(got.Hashes)
	return got, nil
}

func (p *memoryProvenance) Put(_ context.Context, d machine.ImageDigest, pulled Pulled) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = make(map[machine.ImageDigest]Pulled)
	}
	pulled.Hashes = slices.Clone(pulled.Hashes)
	p.m[d] = pulled
	return nil
}

func (p *memoryProvenance) Forget(_ context.Context, gone func(machine.ImageDigest) bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.m, func(d machine.ImageDigest, _ Pulled) bool { return gone(d) })
	return nil
}

// AddHash returns the record with the hash added, the oldest dropped past
// MaxPulledHashes. A record that is Public stays so.
func (p Pulled) AddHash(hash string) Pulled {
	if p.Public || slices.Contains(p.Hashes, hash) {
		return p
	}
	hashes := append(slices.Clone(p.Hashes), hash)
	if len(hashes) > MaxPulledHashes {
		hashes = hashes[len(hashes)-MaxPulledHashes:]
	}
	return Pulled{Hashes: hashes}
}
