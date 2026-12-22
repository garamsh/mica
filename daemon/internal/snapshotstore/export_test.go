package snapshotstore

// SetFault makes the Store ask fault before each step of Put and Remove, and
// fail the step with what it returns.
func (s *Store) SetFault(fault func(step string) error) { s.fault = fault }

// Digest returns the OCI digest of b, as the store names a blob.
func Digest(b []byte) string { return digestOf(b) }
