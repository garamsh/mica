package run

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/init/upgrade"
)

// naruInfo is the file init writes of the naru it runs: its version, the slot it booted from
// (`default` or `trial`) and how the last upgrade ended, which is absent while none has.
type naruInfo struct {
	Version     string       `json:"version"`
	Slot        string       `json:"slot"`
	LastUpgrade *lastUpgrade `json:"lastUpgrade,omitempty"`
}

// lastUpgrade is how the last upgrade of the host's naru ended, as init records it. Time is RFC 3339.
type lastUpgrade struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
	Time   string `json:"time"`
}

// writeInitStatus writes path, the body of naruInfo, which is the one definition of the
// file's shape, with the version, the slot and the last upgrade of u, atomically, so
// mvm-hostd never reads half of it.
func writeInitStatus(path, version string, u *upgrade.Upgrader) error {
	st := naruInfo{Version: version, Slot: u.Slot()}
	if last, ok := u.Last(); ok {
		st.LastUpgrade = &lastUpgrade{From: last.From, To: last.To, Result: last.Result, Reason: last.Reason, Time: last.Time}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicfile.Write(path, b, 0o644)
}
