package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	pb "github.com/garamsh/mica/daemon/internal/supervisorapi/v1alpha1"
)

func hostDirectoryRequest(runDir string) *pb.StartRequest {
	return &pb.StartRequest{
		RunDir: runDir,
		HostDirectory: &pb.HostDirectory{
			Virtiofsd: "/usr/lib/virtiofsd",
			Root:      "/srv/share",
			Path:      "/srv/share/a",
			Uid:       1001,
			Gid:       1002,
			Socket:    filepath.Join(runDir, "virtiofsd.sock"),
		},
	}
}

// The command line serves the one directory inside a namespace sandbox, names
// every flag whose default matters, and squashes every guest id to the owner's,
// which is what makes a write of the guest land as the owning user (ADR 0110).
func TestVirtiofsdArgs(t *testing.T) {
	got := virtiofsdArgs(hostDirectoryRequest("/run/m").GetHostDirectory(), "/state/hostdir")
	assert.Equal(t, []string{
		"--fd=3",
		"--shared-dir=/state/hostdir",
		"--sandbox=namespace",
		"--thread-pool-size=0",
		"--seccomp=kill",
		"--cache=auto",
		"--inode-file-handles=never",
		"--posix-acl=never",
		"--security-label=never",
		"--no-announce-submounts",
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
		"no root of the node":      func(r *pb.StartRequest) { r.HostDirectory.Root = "" },
		"the root of the host":     func(r *pb.StartRequest) { r.HostDirectory.Root = "/" },
		"the root itself":          func(r *pb.StartRequest) { r.HostDirectory.Path = "/srv/share" },
		"a path beside the root":   func(r *pb.StartRequest) { r.HostDirectory.Path = "/srv/share-other/a" },
		"a path above the root":    func(r *pb.StartRequest) { r.HostDirectory.Path = "/srv/a" },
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

// shareTree makes root/a/b, owned by the test's user, and a directory outside
// the root with a file the guest must never see.
func shareTree(t *testing.T) (root, shared, outside string) {
	t.Helper()
	base := t.TempDir()
	root, outside = filepath.Join(base, "root"), filepath.Join(base, "outside")
	shared = filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600))
	return root, shared, outside
}

func ownedRequest(t *testing.T, root, shared string) *pb.StartRequest {
	t.Helper()
	run := t.TempDir()
	req := hostDirectoryRequest(run)
	req.HostDirectory.Root, req.HostDirectory.Path = root, shared
	req.HostDirectory.Uid, req.HostDirectory.Gid = uint32(os.Getuid()), uint32(os.Getgid())
	req.Uid, req.Gid = req.HostDirectory.Uid, req.HostDirectory.Gid
	return req
}

// The directory opens beneath the root and follows no link: a link anywhere in
// the path, the last part included, is refused, and so is a path that is not
// below the root, however it is written (ADR 0110).
func TestOpenBeneath(t *testing.T) {
	root, shared, outside := shareTree(t)
	f, err := openBeneath(root, shared)
	require.NoError(t, err)
	var got, want unix.Stat_t
	require.NoError(t, unix.Fstat(int(f.Fd()), &got))
	require.NoError(t, unix.Stat(shared, &want))
	assert.Equal(t, want.Ino, got.Ino)
	f.Close()

	require.NoError(t, os.Symlink(outside, filepath.Join(root, "link")))
	require.NoError(t, os.Symlink("a", filepath.Join(root, "inside")))
	require.NoError(t, os.Symlink("b", filepath.Join(root, "a", "last")))
	for name, path := range map[string]string{
		"a link out of the root":     filepath.Join(root, "link"),
		"a link inside the root":     filepath.Join(root, "inside", "b"),
		"a link inside as the last":  filepath.Join(root, "a", "last"),
		"a link as the last part":    filepath.Join(root, "a", "last"),
		"a path through a link out":  filepath.Join(root, "link", "x"),
		"the root itself":            root,
		"a directory above the root": filepath.Dir(root),
		"a sibling of the root":      outside,
		"a file that is not there":   filepath.Join(root, "a", "none"),
	} {
		t.Run(name, func(t *testing.T) {
			f, err := openBeneath(root, path)
			if f != nil {
				f.Close()
			}
			assert.Error(t, err)
		})
	}
}

// A directory replaced by a link after micad resolved and the supervisor checked
// the request is refused where the supervisor opens it, before a socket is made
// or virtiofsd started: the check and the open are one act (ADR 0110).
func TestStartVirtiofsd_RefusesALinkPutInThePathAfterTheCheck(t *testing.T) {
	root, shared, outside := shareTree(t)
	req := ownedRequest(t, root, shared)
	require.NoError(t, checkHostDirectory(req), "the request is valid when it arrives")

	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(root, "a.moved")))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "a")))
	require.NoError(t, os.Mkdir(filepath.Join(outside, "b"), 0o755))

	_, err := startVirtiofsd(t.TempDir(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without following a link")
	_, statErr := os.Stat(req.HostDirectory.Socket)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "no socket is made for a directory that was refused")
}

// A link that stays inside the root is refused as well: the path micad resolved
// has none, so one that is there now was put there.
func TestStartVirtiofsd_RefusesALinkThatStaysInsideTheRoot(t *testing.T) {
	root, shared, _ := shareTree(t)
	req := ownedRequest(t, root, shared)
	require.NoError(t, os.Rename(filepath.Join(root, "a"), filepath.Join(root, "a.moved")))
	require.NoError(t, os.Symlink("a.moved", filepath.Join(root, "a")))

	_, err := startVirtiofsd(t.TempDir(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without following a link")
}

// A directory replaced by another that is owned by someone else is refused
// too: what is checked is the directory that was opened.
func TestStartVirtiofsd_RefusesADirectoryOfAnotherOwner(t *testing.T) {
	root, shared, _ := shareTree(t)
	req := ownedRequest(t, root, shared)
	req.HostDirectory.Uid++
	_, err := startVirtiofsd(t.TempDir(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the")
}

// serve runs serveMain in a mount namespace other than the one the directory
// was opened and cloned in, as root, as the supervisor's child does: the
// directory is opened beneath the root, then
// replaced by a link to another, and what virtiofsd, a stand-in, finds at the
// mount point is the directory that was opened.
func init() {
	cases["serve"] = func(raw []byte) (map[string]string, error) {
		var a struct{ Root, Shared, Outside, Fake string }
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		dir, err := openBeneath(a.Root, a.Shared)
		if err != nil {
			return nil, err
		}
		// What an attacker with write access to the root does between the open and
		// the mount: the directory goes and a link to a directory outside takes
		// its place.
		moved := filepath.Join(a.Root, "a.moved")
		if err := os.Rename(filepath.Join(a.Root, "a"), moved); err != nil {
			return nil, err
		}
		if err := os.Symlink(a.Outside, filepath.Join(a.Root, "a")); err != nil {
			return nil, err
		}
		if err := os.Mkdir(filepath.Join(a.Outside, "b"), 0o755); err != nil {
			return nil, err
		}
		mountPoint := filepath.Join(filepath.Dir(a.Root), "hostdir")
		if err := os.Mkdir(mountPoint, 0o700); err != nil {
			return nil, err
		}
		// The supervisor clones the directory's mount in its own namespace and its
		// child serves it from a namespace of its own: serveMain finds the clone as
		// descriptor 4 and runs on a thread that has left the namespace the
		// directory was opened in, as the child does.
		tree, err := cloneDirectory(dir)
		if err != nil {
			return nil, err
		}
		// The clone is already descriptor 4 when one more descriptor was inherited,
		// and dup3 refuses a descriptor onto itself.
		if int(tree.Fd()) != directoryFD {
			if err := unix.Dup3(int(tree.Fd()), directoryFD, 0); err != nil {
				return nil, err
			}
		}
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
			return nil, err
		}
		os.Exit(serveMain([]string{mountPoint, a.Fake, mountPoint}))
		return nil, nil
	}
}

func TestServeMain_MountsTheDirectoryThatWasOpened(t *testing.T) {
	root, shared, outside := shareTree(t)
	require.NoError(t, os.WriteFile(filepath.Join(shared, "mine"), nil, 0o644))
	fake := filepath.Join(t.TempDir(), "virtiofsd")
	script := "#!/bin/sh\nprintf '{\"seen\":\"%s\",\"env\":\"%s\"}' \"$(ls \"$1\" | tr '\\n' ' ')\" \"$(env | grep -v '^\\(PWD\\|SHLVL\\|_\\|OLDPWD\\)=' | wc -l | tr -d ' ')\"\n"
	require.NoError(t, os.WriteFile(fake, []byte(script), 0o755))

	res := inMountNamespace(t, "serve", map[string]string{"Root": root, "Shared": shared, "Outside": outside, "Fake": fake})
	assert.Equal(t, "mine ", res["seen"], "virtiofsd sees the directory that was opened, not what the name leads to now")
	assert.Equal(t, "0", res["env"], "virtiofsd is given no environment of the supervisor's")
}
