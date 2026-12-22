package hostnet

// Dump is dump, for the tests that list what the kernel holds.
func Dump[T any](read func() ([]T, error)) ([]T, error) {
	return dump(read)
}
