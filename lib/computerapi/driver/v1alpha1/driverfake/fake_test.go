package driverfake_test

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/driverfake"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	"github.com/garamsh/mica/lib/computerapi/internal/conformance"
)

// serve makes a fake driver of its own, and what the suite needs to know of it.
func serve(t *testing.T, kind string, broken ...driverfake.Fault) drivertest.Config {
	t.Helper()
	d := driverfake.New(driverfake.Options{Kind: kind})
	t.Cleanup(d.Close)
	for _, f := range broken {
		d.Break(f)
	}
	path := filepath.Join(t.TempDir(), "driver.sock")
	lis, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	go func() { _ = d.Serve(lis) }()
	pools := uint64(0)
	cfg := drivertest.Config{
		Kind:   kind,
		Dial:   func(ctx context.Context) (net.Conn, error) { return new(net.Dialer).DialContext(ctx, "unix", path) },
		Change: d.Change,
		Fill:   d.Fill,
		Held:   d.Held,
		Memory: func() (*driverv1alpha1.SharedMemory, io.ReaderAt) {
			pools++
			file, err := os.CreateTemp(t.TempDir(), "frames")
			require.NoError(t, err)
			t.Cleanup(func() { _ = file.Close() })
			m := &driverv1alpha1.SharedMemory{Pool: pools, Path: file.Name(), Slots: 3, SlotBytes: 1 << 20}
			require.NoError(t, file.Truncate(int64(m.GetSlots())*int64(m.GetSlotBytes())))
			return m, file
		},
	}
	if len(broken) > 0 {
		cfg.Wait = 2 * time.Second
	}
	return cfg
}

func TestTheFakePassesTheSuite(t *testing.T) {
	for _, kind := range driverfake.Kinds {
		for _, s := range drivertest.Scenarios() {
			if s.Applies(kind) {
				t.Run(strings.ReplaceAll(kind, "/", "-")+"/"+s.Name, func(t *testing.T) {
					t.Parallel()
					s.Check(t, serve(t, kind))
				})
			}
		}
	}
}

func TestABrokenFakeFailsTheSuite(t *testing.T) {
	const (
		monitor, keyboard   = computerapi.CapabilityMonitor, computerapi.CapabilityKeyboard
		speaker, microphone = computerapi.CapabilitySpeaker, computerapi.CapabilityMicrophone
		elements            = computerapi.CapabilityElements
	)
	broken := map[driverfake.Fault]struct{ kind, scenario string }{
		driverfake.KeepsTheOldHost:       {keyboard, "OneHost"},
		driverfake.KeepsHeldWithoutHost:  {keyboard, "ActionsConnectionEnds"},
		driverfake.StopWaits:             {microphone, "StopDoesNotWait"},
		driverfake.StopKeepsHeld:         {keyboard, "Stop"},
		driverfake.DoesAnOldEpoch:        {keyboard, "Stop"},
		driverfake.IgnoresSilence:        {keyboard, "Silence"},
		driverfake.EndsTwice:             {keyboard, "Order"},
		driverfake.DoesALateAction:       {microphone, "Expiry"},
		driverfake.HidesWhatWasDone:      {keyboard, "Order"},
		driverfake.ObservesUnasked:       {monitor, "Watch"},
		driverfake.NamesNoAction:         {monitor, "Resize"},
		driverfake.WritesHeldSlots:       {monitor, "Slots"},
		driverfake.SplitsARedraw:         {monitor, "Redraw"},
		driverfake.IgnoresSendWhole:      {monitor, "SendWhole"},
		driverfake.IgnoresUnknownFields:  {keyboard, "UnknownFields"},
		driverfake.ActsWithoutStop:       {keyboard, "NoStopConnection"},
		driverfake.OldPairEndsTheNew:     {keyboard, "OldPairEnds"},
		driverfake.NamesNoAnswer:         {monitor, "SendWhole"},
		driverfake.ForgetsTrees:          {elements, "SetValue"},
		driverfake.CutsNoTree:            {elements, "Tree"},
		driverfake.ForgetsOldPairs:       {keyboard, "OldPairEnds"},
		driverfake.LetsGoForTheNextHost:  {keyboard, "ActionsConnectionEnds"},
		driverfake.SaysNeutralAndHolds:   {keyboard, "Silence"},
		driverfake.SaysNeutralFirst:      {microphone, "SilenceEndsASpeak"},
		driverfake.OutlivesItsStop:       {keyboard, "StopConnectionEnds"},
		driverfake.TakesAnyLength:        {keyboard, "Bounds"},
		driverfake.StartsWithoutMemory:   {monitor, "OpenRefused"},
		driverfake.NamesNoEpoch:          {keyboard, "Silence"},
		driverfake.DeclaresAShortSilence: {keyboard, "Open"},
		driverfake.DeclaresALongSide:     {monitor, "Open"},
		driverfake.NamesTooMany:          {elements, "ManyActions"},
		driverfake.CountsEveryChannel:    {speaker, "Sound"},
		driverfake.NamesNoParent:         {elements, "Tree"},
	}
	require.Len(t, broken, int(driverfake.LastFault), "every fault has a scenario")
	for fault, found := range broken {
		t.Run(found.scenario, func(t *testing.T) {
			t.Parallel()
			i := slices.IndexFunc(drivertest.Scenarios(), func(s drivertest.Scenario) bool { return s.Name == found.scenario })
			require.GreaterOrEqual(t, i, 0)
			failures := conformance.Record(t.Context(), func(r conformance.T) {
				drivertest.Scenarios()[i].Check(r, serve(t, found.kind, fault))
			})
			require.NotEmpty(t, failures, "the suite passes a driver with fault %d", fault)
			t.Log(failures[0])
		})
	}
}

// notSeen are the requirements no connection to a driver shows broken, with why.
var notSeen = map[string]string{
	"DC-1": "it binds the computer that runs the drivers; ParseDeclarations holds the part a declaration shows",
}

func TestEveryRequirementHasAScenario(t *testing.T) {
	doc, err := os.ReadFile("../../../../../docs/architecture/device-driver.md")
	require.NoError(t, err)
	var stated, covered []string
	for _, m := range regexp.MustCompile(`\*\*\[(DC-\d+)\]`).FindAllStringSubmatch(string(doc), -1) {
		stated = append(stated, m[1])
	}
	for _, s := range drivertest.Scenarios() {
		covered = append(covered, s.Covers...)
	}
	for tag := range notSeen {
		covered = append(covered, tag)
	}
	slices.Sort(stated)
	slices.Sort(covered)
	assert.Equal(t, stated, slices.Compact(covered))
}
