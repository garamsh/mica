package shimapi

// SetShimRelease has Dial send and check r as the shim's release until the
// test ends.
func SetShimRelease(cleanup func(func()), r string) {
	old := shimRelease
	shimRelease = func() string { return r }
	cleanup(func() { shimRelease = old })
}
