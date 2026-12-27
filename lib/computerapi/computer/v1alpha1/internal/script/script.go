// Package script holds the commands the conformance suite of the Computer contract runs. A real
// computer runs them with a POSIX shell, cat, seq and sleep; the fake computer knows them by name.
package script

import "strconv"

// Shell scripts, each the argument of "sh -c".
const (
	Fail = "exit 3"
	Err  = "echo oops >&2"
	// Stubborn does not end at SIGTERM.
	Stubborn = "trap '' TERM; echo ready; while :; do sleep 1; done"
	// Group has a child that says so when a signal reaches it, and ends after it.
	// Both drop their errors once the child runs: a shell may report the sleep the signal ended, or
	// the child it waited for twice.
	Group = "trap 'wait; exit 0' TERM; (trap 'echo child ended; exit 0' TERM; echo ready; exec 2>/dev/null; while :; do sleep 0.1; done) & exec 2>/dev/null; wait; wait"
)

// firstLine is the first line Lines writes.
const firstLine = 1000000

// LineBytes is the length of each line of Lines.
const LineBytes = 8

// Echo writes text and a newline.
func Echo(text string) []string { return []string{"echo", text} }

// Shell runs one of the scripts.
func Shell(script string) []string { return []string{"sh", "-c", script} }

// Copy writes its input to its output until the input ends.
func Copy() []string { return []string{"cat"} }

// Wait runs until a signal ends it and reads no input.
func Wait() []string { return []string{"sleep", "600"} }

// Lines writes n lines, each a number of seven digits, so that an offset tells the bytes there.
func Lines(n int) []string {
	return []string{"seq", strconv.Itoa(firstLine), strconv.Itoa(firstLine + n - 1)}
}

// LinesAt answers the size bytes Lines writes from offset on.
func LinesAt(offset uint64, size int) []byte {
	out := make([]byte, 0, size+LineBytes)
	for line := offset / LineBytes; len(out) < size+int(offset%LineBytes); line++ {
		out = append(strconv.AppendUint(out, firstLine+line, 10), '\n')
	}
	return out[offset%LineBytes:][:size]
}
