// Package drivertest is the conformance suite of the Driver contract, version v1alpha1. It is the
// host of one driver, which it reaches over the connections a host opens, so it runs against the
// fake driver and against a real one in a guest alike. docs/architecture/device-driver.md states the
// requirements each scenario names.
package drivertest

import (
	"context"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/internal/conformance"
)

// T is what a scenario needs of a test; *testing.T is one.
type T = conformance.T

// Config is the driver under test. A scenario that needs a field which is not set fails and names
// it.
type Config struct {
	// Kind is the device and its version, such as "monitor/v1alpha1".
	Kind string
	// Dial opens a connection to the driver's port.
	Dial func(context.Context) (net.Conn, error)
	// Settings are given in Open; a JSON object, "{}" when it is empty.
	Settings string
	// Memory makes new, empty shared memory for a monitor, with at least two slots: what Open names,
	// and the memory as the host reads it. Each has a pool of its own.
	Memory func() (*driverv1alpha1.SharedMemory, io.ReaderAt)
	// Change has a program change what the device shows, in two parts of one redraw; for a monitor
	// and the elements.
	Change func()
	// Fill has a program show more elements than one tree holds; for the elements.
	Fill func()
	// Held answers the codes of the buttons or keys that are down as a program in the computer sees
	// them, whatever the driver says; for a pointer and a keyboard.
	Held func() []uint32
	// Wait is how long the suite waits for what has to happen; 10 seconds when it is 0.
	Wait time.Duration
}

func (c Config) wait() time.Duration {
	if c.Wait == 0 {
		return 10 * time.Second
	}
	return c.Wait
}

// Scenario is one check of the suite.
type Scenario struct {
	Name string
	// Covers are the requirements it looks at; none when it looks at what a message of a device says.
	Covers []string
	// Kinds are the devices it is for; all when it is empty.
	Kinds []string

	run func(*suite)
}

// Check runs the scenario against the driver of cfg.
func (s Scenario) Check(t T, cfg Config) { s.run(&suite{T: t, Config: cfg}) }

// Applies answers whether the scenario is one for the device.
func (s Scenario) Applies(kind string) bool {
	return len(s.Kinds) == 0 || slices.Contains(s.Kinds, kind)
}

var (
	monitors    = []string{computerapi.CapabilityMonitor}
	pointers    = []string{computerapi.CapabilityPointer}
	keyboards   = []string{computerapi.CapabilityKeyboard}
	microphones = []string{computerapi.CapabilityMicrophone}
	holders     = slices.Concat(pointers, keyboards)
	shown       = []string{computerapi.CapabilityMonitor, computerapi.CapabilityElements}
	watched     = append(slices.Clone(shown), computerapi.CapabilitySpeaker)
)

// Scenarios answers every scenario.
func Scenarios() []Scenario {
	return []Scenario{
		{Name: "Open", Covers: []string{"DC-2", "DC-3", "DC-8", "DC-13"}, run: checkOpen},
		{Name: "OpenRefused", Covers: []string{"DC-3"}, Kinds: monitors, run: checkOpenRefused},
		{Name: "Bounds", Covers: []string{"DC-2"}, run: checkBounds},
		{Name: "OneHost", Covers: []string{"DC-4"}, run: checkOneHost},
		{Name: "NoStopConnection", Covers: []string{"DC-3", "DC-5"}, run: checkNoStop},
		{Name: "OldPairEnds", Covers: []string{"DC-4"}, Kinds: holders, run: checkOldPair},
		{Name: "ActionsConnectionEnds", Covers: []string{"DC-5"}, Kinds: holders, run: checkActionsEnd},
		{Name: "StopConnectionEnds", Covers: []string{"DC-5"}, Kinds: holders, run: checkStopEnds},
		{Name: "SpeakEndsWithTheStopConnection", Covers: []string{"DC-5"}, Kinds: microphones, run: checkSpeakStopEnds},
		{Name: "Stop", Covers: []string{"DC-6", "DC-7"}, Kinds: holders, run: checkStop},
		{Name: "StopDoesNotWait", Covers: []string{"DC-6"}, Kinds: microphones, run: checkStopAtOnce},
		{Name: "Silence", Covers: []string{"DC-8"}, Kinds: holders, run: checkSilence},
		{Name: "SilenceEndsASpeak", Covers: []string{"DC-8"}, Kinds: microphones, run: checkSpeakSilence},
		{Name: "Order", Covers: []string{"DC-9", "DC-10"}, Kinds: keyboards, run: checkOrder},
		{Name: "Expiry", Covers: []string{"DC-9"}, Kinds: microphones, run: checkExpiry},
		{Name: "Speak", Covers: []string{"DC-9", "DC-10"}, Kinds: microphones, run: checkSpeak},
		{Name: "State", Covers: []string{"DC-10", "DC-12"}, Kinds: holders, run: checkState},
		{Name: "Resize", Covers: []string{"DC-10", "DC-12"}, Kinds: monitors, run: checkResize},
		{Name: "SetValue", Covers: []string{"DC-12", "DC-17"}, Kinds: []string{computerapi.CapabilityElements}, run: checkSetValue},
		{Name: "ManyActions", Covers: []string{"DC-12"}, Kinds: []string{computerapi.CapabilityElements}, run: checkManyActions},
		{Name: "Tree", Covers: []string{"DC-17", "DC-18"}, Kinds: []string{computerapi.CapabilityElements}, run: checkTree},
		{Name: "Watch", Covers: []string{"DC-11"}, Kinds: watched, run: checkWatch},
		{Name: "Sound", Kinds: []string{computerapi.CapabilitySpeaker}, run: checkSound},
		{Name: "Slots", Covers: []string{"DC-13"}, Kinds: monitors, run: checkSlots},
		{Name: "Redraw", Covers: []string{"DC-14"}, Kinds: monitors, run: checkRedraw},
		{Name: "SendWhole", Covers: []string{"DC-15"}, Kinds: shown, run: checkSendWhole},
		{Name: "UnknownFields", Covers: []string{"DC-16"}, Kinds: holders, run: checkUnknownFields},
	}
}

// Run checks the driver of cfg against the contract.
func Run(t *testing.T, cfg Config) {
	for _, s := range Scenarios() {
		if s.Applies(cfg.Kind) {
			t.Run(s.Name, func(t *testing.T) { s.Check(t, cfg) })
		}
	}
}

type suite struct {
	T
	Config
}

func (s *suite) need(set bool, field string) {
	s.Helper()
	require.True(s, set, "Config.%s is not set, and the scenario needs it", field)
}

func (s *suite) eventually(what string, until func() bool) {
	s.Helper()
	deadline := time.Now().Add(s.wait())
	for !until() {
		require.True(s, time.Now().Before(deadline), "waited %s for %s", s.wait(), what)
		s.sleep(2 * time.Millisecond)
	}
}

func (s *suite) sleep(d time.Duration) {
	ctx, cancel := context.WithTimeout(s.Context(), d)
	defer cancel()
	<-ctx.Done()
}
