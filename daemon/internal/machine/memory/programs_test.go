package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

func TestPatchFile_AppliesAUnifiedDiff(t *testing.T) {
	ctx := context.Background()
	g := memory.NewGuest(0)
	g.PutFile("m", "/f", "one\ntwo\nthree\n")
	base, expected := memory.Digest([]byte("one\ntwo\nthree\n")), memory.Digest([]byte("one\n2\nthree\n"))

	_, err := g.PatchFile(ctx, "m", "/f", base, expected, nil, []byte("@@ -1,3 +1,3 @@\n one\n-zwei\n+2\n three\n"))
	require.ErrorIs(t, err, machine.ErrPatchPrecondition, "a diff whose removed line is not in the file")
	got, _ := g.File("m", "/f")
	assert.Equal(t, "one\ntwo\nthree\n", got, "a diff that does not apply changes nothing")

	_, err = g.PatchFile(ctx, "m", "/f", base, memory.Digest([]byte("other")), nil, []byte("@@ -2 +2 @@\n-two\n+2\n"))
	require.ErrorIs(t, err, machine.ErrPatchPrecondition, "a diff that does not reach the expected digest")

	outcome, err := g.PatchFile(ctx, "m", "/f", base, expected, nil, []byte("@@ -2 +2 @@\n-two\n+2\n"))
	require.NoError(t, err)
	assert.Equal(t, machine.PatchApplied, outcome)
	got, _ = g.File("m", "/f")
	assert.Equal(t, "one\n2\nthree\n", got)
}

func TestRewrite_IsADiffFromOneContentToAnother(t *testing.T) {
	g := memory.NewGuest(0)
	g.PutFile("m", "/f", "old")
	_, err := g.PatchFile(context.Background(), "m", "/f", memory.Digest([]byte("old")), memory.Digest([]byte("new\nlines")), nil, memory.Rewrite("old", "new\nlines"))
	require.NoError(t, err)
	got, _ := g.File("m", "/f")
	assert.Equal(t, "new\nlines", got)
}

func TestSearchFiles_APathThatHoldsNothingIsAbsent(t *testing.T) {
	_, err := searchedFiles(t, []string{"/d/a"}, "/missing", "*")
	require.ErrorIs(t, err, machine.ErrFileAbsent)
	_, err = searchedFiles(t, []string{"/d/a"}, "/d/a", "*")
	require.ErrorIs(t, err, machine.ErrNotDirectory)
	got, err := searchedFiles(t, []string{"/d/a"}, "/d", "*.log")
	require.NoError(t, err, "a directory with no match")
	assert.Empty(t, got)
}

// output reads the whole output the guest holds of the command, and its record.
func output(t *testing.T, g *memory.Guest, exec machine.ExecID) (string, machine.ExecRecord) {
	t.Helper()
	var out []byte
	record, err := g.ReadExecOutput(context.Background(), "m", exec, machine.OutputRead{}, func(c machine.OutputChunk) error {
		out = append(out, c.Data...)
		return nil
	})
	require.NoError(t, err)
	return string(out), record
}

func TestRunsPrograms(t *testing.T) {
	ctx := context.Background()
	g := memory.NewGuest(0)
	g.RunsPrograms()
	start := func(exec machine.ExecID, spec machine.ExecSpec) machine.ExecRecord {
		t.Helper()
		record, err := g.Exec(ctx, "m", exec, spec)
		require.NoError(t, err)
		return record
	}

	start("echo", machine.ExecSpec{Command: []string{memory.ProgramEcho, "a", "b"}})
	out, record := output(t, g, "echo")
	assert.Equal(t, "a b\n", out)
	assert.Equal(t, machine.ExecExited, record.Status)

	start("exit", machine.ExecSpec{Command: []string{memory.ProgramExit, "3"}})
	_, record = output(t, g, "exit")
	assert.Equal(t, machine.ExecExited, record.Status)
	assert.Equal(t, int32(3), record.ExitCode)

	record = start("missing", machine.ExecSpec{Command: []string{"/bin/missing"}})
	assert.Equal(t, machine.ExecNotStarted, record.Status)
	assert.NotEmpty(t, record.Reason)

	start("copy", machine.ExecSpec{Command: []string{memory.ProgramCopy}, Stdin: true})
	_, err := g.WriteExecInput(ctx, "m", "copy", 0, []byte("abc"), false)
	require.NoError(t, err)
	_, record = output(t, g, "copy")
	assert.Equal(t, machine.ExecStarted, record.Status, "copy runs until its input closes")
	_, err = g.WriteExecInput(ctx, "m", "copy", 0, []byte("abcd"), true)
	require.NoError(t, err)
	out, record = output(t, g, "copy")
	assert.Equal(t, "abcd", out, "each byte taken once")
	assert.Equal(t, machine.ExecExited, record.Status)

	start("wait", machine.ExecSpec{Command: []string{memory.ProgramWait}})
	require.NoError(t, g.Signal(ctx, "m", "wait", 28), "SIGWINCH ends nothing")
	_, record = output(t, g, "wait")
	assert.Equal(t, machine.ExecStarted, record.Status)
	require.NoError(t, g.Signal(ctx, "m", "wait", 15))
	_, record = output(t, g, "wait")
	assert.Equal(t, int32(15), record.TermSignal)

	start("limit", machine.ExecSpec{Command: []string{memory.ProgramWait}, TimeoutSeconds: 1})
	require.Eventually(t, func() bool {
		_, record := output(t, g, "limit")
		return record.TimedOut && record.TermSignal == 9
	}, 5*time.Second, 20*time.Millisecond, "the time limit ends it with SIGKILL")
}
