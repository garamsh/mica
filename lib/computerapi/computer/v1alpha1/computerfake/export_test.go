package computerfake

import "strconv"

// Fault is a way a test breaks the computer.
type Fault = fault

// Break makes the computer have a fault.
func (c *Computer) Break(f Fault) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.faults[f] = true
}

// Faults are every fault there is, by the name a test gives it.
func Faults() map[string]Fault { return faultNames }

var faultNames = map[string]Fault{
	"a lease never ends":                     faultLeaseNeverEnds,
	"a wake keeps the generation":            faultWakeKeepsGeneration,
	"a key is done again":                    faultRepeatsAKey,
	"a late action is done":                  faultTakesLateActions,
	"a stale observation is taken":           faultTakesStaleObservations,
	"a position needs no observation":        faultNeedsNoObservation,
	"an unknown field is ignored":            faultIgnoresUnknownFields,
	"the last client wins":                   faultLastClientWins,
	"a person does not take over":            faultPersonDoesNotTakeOver,
	"keys stay held":                         faultKeepsKeysHeld,
	"a halt keeps the epoch":                 faultHaltKeepsEpoch,
	"a halt leaves exec":                     faultHaltLeavesExec,
	"an agent resumes a person's halt":       faultAgentResumesAPersonsHalt,
	"a renewal asks nobody":                  faultRenewalAsksNobody,
	"the role is not asked for":              faultRoleIsNotAsked,
	"a held slot is written":                 faultWritesHeldSlots,
	"the pool can be written":                faultPoolIsWritable,
	"new readers keep the pool":              faultKeepsPoolForNewReaders,
	"a queue grows":                          faultQueueGrows,
	"a start under one key is done twice":    faultStartsAKeyTwice,
	"another caller's process is shown":      faultShowsOthersProcesses,
	"input is written twice":                 faultWritesInputTwice,
	"an action ends twice":                   faultEndsTwice,
	"the guest's word is told as the host's": faultSaysHostForGuest,
	"a bound token needs no proof":           faultTakesAnyProof,

	"the end of a device keeps the generation": faultDeviceEndKeepsGeneration,
	"a halt leaves a detached process":         faultHaltLeavesDetached,
	"an old observation is forgotten":          faultForgetsObservations,
	"a session needs no renewal":               faultSessionNeedsNoRenewal,
	"an expired credential is taken":           faultTakesAnExpiredCredential,
	"a session takes both roles":               faultTakesBothRoles,
	"nothing is bounded":                       faultBoundsNothing,
	"a browser's page is let in":               faultLetsPagesIn,
	"new media begins anywhere":                faultNewMediaBeginsAnywhere,
	"no room is kept for a person":             faultKeepsNoRoomForAPerson,
	"the end of any lease lets go":             faultAnyLeaseEndLetsGo,
	"a silent device's action is cancelled":    faultSilentStopIsCancelled,
	"a session is ended untold":                faultEndsASessionUntold,
}

func init() {
	for f := faultLeaseNeverEnds; f <= faultEndsASessionUntold; f++ {
		found := false
		for _, named := range faultNames {
			found = found || named == f
		}
		if !found {
			panic("fault " + strconv.Itoa(int(f)) + " has no name")
		}
	}
}
