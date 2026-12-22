package plugin_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/mvmctl/internal/plugin"
)

// snapshot writes entries as SnapshotScript's find does: path, type, then size and time.
func snapshot(entries ...string) []byte {
	var b strings.Builder
	for _, e := range entries {
		f := strings.Fields(e)
		link := ""
		if len(f) > 4 {
			link = f[4]
		}
		for _, v := range []string{f[1], "755", "0", "0", f[2], f[3], f[0], link} {
			b.WriteString(v)
			b.WriteByte(0)
		}
	}
	return []byte(b.String())
}

func parse(t *testing.T, entries ...string) map[string]plugin.Entry {
	t.Helper()
	m, err := plugin.ParseSnapshot(snapshot(entries...))
	require.NoError(t, err)
	return m
}

var base = []string{
	"/ d 4096 1", "/usr d 4096 1", "/usr/local d 4096 1", "/usr/bin d 4096 1", "/usr/bin/sh f 10 1",
	"/etc d 4096 1", "/etc/hostname f 5 1", "/root d 4096 1", "/var d 4096 1", "/var/log d 4096 1",
	"/var/log/old.log f 3 1", "/bin l 7 1 usr/bin",
}

func TestCompare_KeepsUsrOptAndEtcWithTheirDirectories(t *testing.T) {
	before := parse(t, base...)
	after := parse(t, append(base[1:],
		"/ d 4096 2", "/usr/local d 4096 2", "/usr/local/share d 4096 2", "/usr/local/share/nvm d 4096 2",
		"/usr/local/share/nvm/nvm.sh f 100 2", "/opt d 4096 2", "/opt/py d 4096 2", "/opt/py/python f 9 2",
		"/etc/bash.bashrc f 20 2", "/etc/hostname f 5 1", "/tmp d 4096 2", "/tmp/x f 1 2",
		"/var/log/apt.log f 9 2", "/var/lib/dpkg/status f 9 2", "/etc/ssh/ssh_host_ed25519_key f 9 2")...)
	d := plugin.Compare(before, after)
	require.NoError(t, d.Err())
	assert.Equal(t, []string{"etc", "etc/bash.bashrc", "opt", "opt/py", "opt/py/python", "usr", "usr/local",
		"usr/local/share", "usr/local/share/nvm", "usr/local/share/nvm/nvm.sh"}, d.Kept)
	assert.Equal(t, []string{"/etc/ssh/ssh_host_ed25519_key"}, d.Dropped)
	assert.Equal(t, "etc\x00etc/bash.bashrc\x00", string(d.List()[:len("etc\x00etc/bash.bashrc\x00")]))
}

func TestCompare_RefusesAHomeWriteAndARemoval(t *testing.T) {
	before := parse(t, base...)
	after := parse(t, append(base[:len(base)-1], "/root/.bashrc f 30 2", "/usr/bin/node f 1 2")...)
	d := plugin.Compare(before, after)
	assert.Equal(t, []string{"/bin (removed)", "/root/.bashrc (written)"}, d.Refused)
	err := d.Err()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/root/.bashrc (written)")
	assert.Contains(t, err.Error(), "/bin (removed)")
}

func TestCompare_ADirectoryCountsOnlyItsModeAndOwner(t *testing.T) {
	before := parse(t, base...)
	after := parse(t, append(base[1:], "/ d 9 9", "/root d 8192 9")...)
	assert.Empty(t, plugin.Compare(before, after).Refused)
}

func TestErr_NamesAtMostFortyPaths(t *testing.T) {
	d := plugin.Diff{}
	for range 45 {
		d.Refused = append(d.Refused, "/home/x (written)")
	}
	assert.Contains(t, d.Err().Error(), "and 5 more")
}

func TestParseSnapshot_RefusesATornRecord(t *testing.T) {
	_, err := plugin.ParseSnapshot([]byte("f\x00755\x00"))
	require.Error(t, err)
	_, err = plugin.ParseSnapshot(snapshot("relative f 1 1"))
	require.Error(t, err)
}
