package supervisor

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/garamsh/mvmd/daemon/internal/supervisorapi/v1alpha1"
)

func hostDirectoryRequest(runDir string) *pb.StartRequest {
	return &pb.StartRequest{
		RunDir: runDir,
		HostDirectory: &pb.HostDirectory{
			Virtiofsd: "/usr/lib/virtiofsd",
			Path:      "/srv/share/a",
			Uid:       1001,
			Gid:       1002,
			Socket:    filepath.Join(runDir, "virtiofsd.sock"),
		},
	}
}

// The command line serves the one directory inside a namespace sandbox and
// squashes every guest id to the owner's, which is what makes a write of the
// guest land as the owning user (ADR 0108).
func TestVirtiofsdArgs(t *testing.T) {
	got := virtiofsdArgs(hostDirectoryRequest("/run/m").GetHostDirectory())
	assert.Equal(t, []string{
		"--fd=3",
		"--shared-dir=/srv/share/a",
		"--sandbox=namespace",
		"--translate-uid=squash-guest:0:1001:4294967295",
		"--translate-gid=squash-guest:0:1002:4294967295",
	}, got)
}

func TestCheckHostDirectory(t *testing.T) {
	require.NoError(t, checkHostDirectory(&pb.StartRequest{}), "none is fine")
	require.NoError(t, checkHostDirectory(hostDirectoryRequest("/run/m")))
	for name, change := range map[string]func(*pb.StartRequest){
		"a relative path":          func(r *pb.StartRequest) { r.HostDirectory.Path = "srv/a" },
		"an unclean path":          func(r *pb.StartRequest) { r.HostDirectory.Path = "/srv/../etc" },
		"the root directory":       func(r *pb.StartRequest) { r.HostDirectory.Path = "/" },
		"a relative virtiofsd":     func(r *pb.StartRequest) { r.HostDirectory.Virtiofsd = "virtiofsd" },
		"root as owner":            func(r *pb.StartRequest) { r.HostDirectory.Uid = 0 },
		"root as owning group":     func(r *pb.StartRequest) { r.HostDirectory.Gid = 0 },
		"a socket outside the run": func(r *pb.StartRequest) { r.HostDirectory.Socket = "/tmp/x.sock" },
		"a socket below the run":   func(r *pb.StartRequest) { r.HostDirectory.Socket = "/run/m/sub/x.sock" },
	} {
		t.Run(name, func(t *testing.T) {
			r := hostDirectoryRequest("/run/m")
			change(r)
			assert.Error(t, checkHostDirectory(r))
		})
	}
}

// The socket is made before virtiofsd starts, listens, is the Machine's alone,
// and reaches virtiofsd as descriptor 3.
func TestStartVirtiofsd_GivesItsListeningSocketAsDescriptor3(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "args")
	// A stand-in that records its arguments and whether descriptor 3 is a socket.
	fake := filepath.Join(dir, "virtiofsd")
	script := "#!/bin/sh\necho \"$@\" > " + out + "\nif [ -S /proc/self/fd/3 ]; then echo socket >> " + out + "; fi\nexec sleep 5\n"
	require.NoError(t, os.WriteFile(fake, []byte(script), 0o755))

	req := hostDirectoryRequest(dir)
	req.HostDirectory.Virtiofsd = fake
	req.Uid, req.Gid = uint32(os.Getuid()), uint32(os.Getgid())
	pid, err := startVirtiofsd(req)
	require.NoError(t, err)
	p, _ := os.FindProcess(pid)
	t.Cleanup(func() { _ = p.Kill() })

	info, err := os.Stat(req.HostDirectory.Socket)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSocket|0o600, info.Mode())

	require.Eventually(t, func() bool { b, _ := os.ReadFile(out); return strings.Contains(string(b), "socket\n") }, 3*time.Second, 20*time.Millisecond)
	b, _ := os.ReadFile(out)
	assert.Contains(t, string(b), "--shared-dir=/srv/share/a")

	// A client can connect: the socket listens.
	c, err := net.Dial("unix", req.HostDirectory.Socket)
	require.NoError(t, err)
	c.Close()
}
