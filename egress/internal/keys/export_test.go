package keys

// SetEUID makes the gateway's user uid until the test's cleanup restores it.
func SetEUID(uid int) (restore func()) {
	old := euid
	euid = func() int { return uid }
	return func() { euid = old }
}
