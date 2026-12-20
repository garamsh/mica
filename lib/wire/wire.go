// Package wire holds the values two parts of naru agree on without calling each other: where the
// data disk is and what it is called, the EFI system partition's GUID, the ports and the form of an
// enrollment key. Each is defined here once and imported by every Go user.
package wire

import (
	"encoding/hex"
	"strings"
	"time"
)

// The data disk and the programs the image carries.
const (
	// DataLabel and DataMount are the data disk's file system label and its mount point.
	DataLabel = "NARUDATA"
	DataMount = "/var/lib/naru"
	// ResetMarker is the file mvm-hostd writes to ask init for a reset at its next boot, in init's
	// store directory on the data disk (naru ADR 0082). Both read this one path.
	ResetMarker = DataMount + "/config/reset.json"
	// HostdDir is mvm-hostd's directory on the data disk, which holds the host's key beside the
	// certificate orch issued for it.
	HostdDir = DataMount + "/hostd"
	// MvmdStateDir is mvmd's state directory, on the data disk, whose file system has fs-verity for
	// the Image Store (naru ADR 0003).
	MvmdStateDir = DataMount + "/mvmd"
	// MvmdStorageMount is where the first storage disk is mounted. It holds what mvmd keeps on one
	// XFS with reflinks: the disks, the snapshots and the Machines' run directories (naru ADR 0073).
	MvmdStorageMount = DataMount + "/mvmd-storage"
	// MkfsPath is the mkfs.ext4 the image carries (naru ADR 0011), which init runs and mvmd's disk.mkfs names.
	MkfsPath = "/bin/mkfs.ext4"
	// GuestManifest is guest.json, which the image carries beside the guest kernels and initrds it
	// names (naru ADR 0010). A file of spec.files with `template: guest` is rendered from it at each write,
	// so the digests a configuration names are the booted image's own.
	GuestManifest = "/usr/lib/naru/guest/guest.json"
	// ESPGUID is the fixed partition GUID of the EFI system partition of the image's disk, which
	// image/host/disk/disk.env also holds as ESP_GUID (naru ADR 0020). The partition is found by it, not
	// by a device name.
	ESPGUID = "cb4162e7-9d1e-48df-b937-f5792071b950"
)

// DataResetKeeps are the paths on the data disk that a reset of scope data keeps (naru ADR 0129); init
// removes everything else. They are init's store, which holds the stored configuration; the system
// extensions, images named by their digests that the stored configuration names; the file system's
// lost+found; and the host's identity in HostdDir: its key, the certificate orch issued for it, the
// serving pair a rotation or a renewal stored, and the serial of a retire not yet done. mvm-hostd
// keeps the identity at these paths.
var DataResetKeeps = []string{
	DataMount + "/config",
	DataMount + "/extensions",
	DataMount + "/lost+found",
	HostdDir + "/host.key",
	HostdDir + "/host.crt",
	HostdDir + "/host.retire",
	HostdDir + "/serving.pem",
}

// The TCP ports of the APIs.
const (
	// HostAPIPort is the port mvm-hostd serves the host API on (naru ADR 0028).
	HostAPIPort = "7443"
	// NodeAPIPort is the port init serves the Node API on by default (naru ADR 0017).
	NodeAPIPort = "50000"
	// MachineAPIPort is the port every orch member serves the Machine API on (naru ADR 0108 item 3).
	MachineAPIPort = "7600"
)

// What mvm-hostd and mvm-proxy share on a proxy host (naru ADR 0112 items 4 and 5).
const (
	// ProxyUID is the user and group mvm-proxy runs as. The routes file is in its group.
	ProxyUID uint32 = 6003
	// ProxyRoutesDir holds ProxyRoutesFile, the route table of the proxy,
	// mode 0640 in ProxyUID's group. It is on the data disk, so a proxy that restarts forwards on
	// the table it had while that table is young enough.
	ProxyRoutesDir  = DataMount + "/proxy-routes"
	ProxyRoutesFile = ProxyRoutesDir + "/routes.json"
	// ProxyRunDir is the proxy's own directory, and ProxyRevisionFile in it the revision of the
	// table the proxy has loaded, in decimal, which hostd answers orch's push with.
	ProxyRunDir       = "/run/mvm-proxy"
	ProxyRevisionFile = ProxyRunDir + "/revision"
	// ProxyHealthAddr is where the proxy answers GET /healthz, on the host's loopback.
	ProxyHealthAddr = "127.0.0.1:7480"
	// ProxyMaxRouteMaxAge is the longest --route-max-age a proxy may be given: orch waits a proxy's
	// max age out before it reuses an address, so a longer one would hold every Machine's delete.
	ProxyMaxRouteMaxAge = 24 * time.Hour
	// ProxyPort is the port the proxy terminates TLS on.
	ProxyPort = "443"
	// ProxyRedirectListen is where the proxy answers plain HTTP with a redirect to https on the
	// same name, and ProxyRedirectPort its port, which a proxy exposure's port 80 reaches.
	ProxyRedirectListen = "0.0.0.0:80"
	ProxyRedirectPort   = 80
)

// ProxyMaxConns bounds the client connections mvm-proxy holds at once.
const ProxyMaxConns = 4096

// EnrollKeyPrefix starts every enrollment key orch issues; the rest is the hex of EnrollKeyBytes
// random bytes, in lowercase.
const (
	EnrollKeyPrefix = "naru-ek-"
	EnrollKeyBytes  = 32
)

// EnrollKey returns the enrollment key made of secret.
func EnrollKey(secret [EnrollKeyBytes]byte) string {
	return EnrollKeyPrefix + hex.EncodeToString(secret[:])
}

// IsEnrollKey reports whether k has the form EnrollKey returns.
func IsEnrollKey(k string) bool {
	rest, ok := strings.CutPrefix(k, EnrollKeyPrefix)
	if !ok || len(rest) != 2*EnrollKeyBytes {
		return false
	}
	_, err := hex.DecodeString(rest)
	return err == nil && rest == strings.ToLower(rest)
}
