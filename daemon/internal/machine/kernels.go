package machine

import "slices"

// KernelFile is a guest kernel the node offers: its path on the host and its
// SHA-256 digest in hex (ADR 0045).
type KernelFile struct {
	Path   string
	SHA256 string
}

// Kernels are the guest kernels a node offers, each by name, and the name a
// Machine created without one gets (ADR 0045).
type Kernels struct {
	Default string
	Offered map[string]KernelFile
}

// Names lists the offered names in order.
func (k Kernels) Names() []string {
	names := make([]string, 0, len(k.Offered))
	for name := range k.Offered {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// resolve returns the kernel a name selects, the empty name being the node's
// default.
func (k Kernels) resolve(name string) (string, KernelFile, bool) {
	if name == "" {
		name = k.Default
	}
	file, ok := k.Offered[name]
	return name, file, ok
}

// restored returns the name a Machine restored from a snapshot records, which
// is what its next start boots: that of an offered kernel with the snapshot's
// digest, and of several the preferred name, then the default, then the first
// by name; the node's default when none has the digest (ADR 0209).
func (k Kernels) restored(digest, preferred string) string {
	for _, name := range append([]string{preferred, k.Default}, k.Names()...) {
		if f, ok := k.Offered[name]; ok && f.SHA256 == digest {
			return name
		}
	}
	return k.Default
}
