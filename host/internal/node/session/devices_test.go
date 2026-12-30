package session_test

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices"
	"github.com/garamsh/mica/host/internal/devices/computer"
	"github.com/garamsh/mica/host/internal/devices/devicestest"
	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

var onDevices = []string{computerapi.CapabilityMonitor, computerapi.CapabilityPointer, computerapi.CapabilityKeyboard}

// redraw is how long the program of the desk takes to show what an action did.
const redraw = 10 * time.Millisecond

// desk is a guest whose screen shows what the pointer and the keyboard do.
func desk(t *testing.T) *devicestest.Guest {
	var guest *devicestest.Guest
	guest = devicestest.NewGuest(t, func(_ string, action *driverv1alpha1.Perform) {
		at := action.GetPointer().GetClick().GetAt()
		if at == nil && action.GetKeyboard() == nil {
			return
		}
		time.AfterFunc(redraw, func() {
			if at != nil {
				guest.Fake(computerapi.CapabilityMonitor).Paint(at.GetX(), at.GetY())
			} else {
				guest.Fake(computerapi.CapabilityMonitor).Change()
			}
		})
	})
	return guest
}

// turnOn has the sessions have the devices of the guest, once each is up.
func turnOn(t *testing.T, c *session.Computer, guest *devicestest.Guest) *computer.Computer {
	t.Helper()
	relay := &devices.Relay{}
	cfg := computer.Config{Guest: guest, Start: devicestest.Start(t), Listener: relay, Log: slog.New(slog.DiscardHandler)}
	for _, name := range onDevices {
		cfg.Devices = append(cfg.Devices, computer.Device{Capability: name, Settings: "{}"})
	}
	driven := computer.New(cfg)
	t.Cleanup(guest.Close)
	t.Cleanup(driven.Close)
	relay.Tell(c.TurnOn(driven))
	require.Eventually(t, func() bool {
		return !slices.ContainsFunc(onDevices, func(name string) bool { return !driven.States()[name].Up })
	}, 10*time.Second, time.Millisecond)
	return driven
}

// TestTheDevicesPassTheComputerContract runs the scenarios of the contract's suite that need a device
// against a computer with fake drivers. The network has no picture.
func TestTheDevicesPassTheComputerContract(t *testing.T) {
	for name, onSocket := range map[string]bool{"unix": true, "websocket": false} {
		capabilities := append([]string{computerapi.CapabilitySession, computerapi.CapabilityProcess}, onDevices...)
		if !onSocket {
			capabilities = slices.DeleteFunc(capabilities, func(c string) bool { return c == computerapi.CapabilityMonitor })
		}
		for _, s := range computertest.Scenarios(computertest.PartSession) {
			if !slices.ContainsFunc(s.Needs, func(need string) bool { return slices.Contains(onDevices, need) }) {
				continue
			}
			t.Run(name+"/"+s.Name, func(t *testing.T) {
				t.Parallel()
				if slices.Contains(needBaseCalls, s.Name) {
					t.Skip("it makes a base call")
				}
				if strings.HasPrefix(s.Name, "BoundToken") {
					t.Skip("it needs what verifies a token, which is the node API's")
				}
				guest := desk(t)
				cfg := serve(t, onSocket, func(c *session.Computer) { turnOn(t, c, guest) })
				cfg.ClickAt, cfg.KnowsCauses = &pointerv1alpha1.Position{X: 20, Y: 40}, true
				cfg.EndDevice = func(capability string) { guest.Fake(capability).Close() }
				cfg.StallDevice = func(capability string) { guest.Fake(capability).Stall() }
				if !s.Applies(cfg, capabilities) {
					t.Skip("it needs what this computer does not offer")
				}
				s.Check(t, cfg)
			})
		}
	}
}
