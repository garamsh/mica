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

// DrawLate has programs draw for a click only after the pointer was seen to move, as real ones do.
func (c *Computer) DrawLate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drawsLate = true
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
	"a proof is taken twice":                 faultTakesAUsedProof,

	"the end of a device keeps the generation":                faultDeviceEndKeepsGeneration,
	"a halt leaves a detached process":                        faultHaltLeavesDetached,
	"an old observation is forgotten":                         faultForgetsObservations,
	"a session needs no renewal":                              faultSessionNeedsNoRenewal,
	"an expired credential is taken":                          faultTakesAnExpiredCredential,
	"a session takes both roles":                              faultTakesBothRoles,
	"nothing is bounded":                                      faultBoundsNothing,
	"a browser's page is let in":                              faultLetsPagesIn,
	"new media begins anywhere":                               faultNewMediaBeginsAnywhere,
	"no room is kept for a person":                            faultKeepsNoRoomForAPerson,
	"the end of any lease lets go":                            faultAnyLeaseEndLetsGo,
	"a silent device's action is cancelled":                   faultSilentStopIsCancelled,
	"a session is ended untold":                               faultEndsASessionUntold,
	"what a still person holds stays held":                    faultStillPersonHolds,
	"a session's halt stops other sessions":                   faultHaltStopsOtherSessions,
	"the kept place is not given anew":                        faultKeptPlaceIsNotGivenAnew,
	"closed pools are free":                                   faultClosedPoolsAreFree,
	"a refused upgrade ends the kept session":                 faultReplacesBeforeItAsks,
	"a resume asks for no role":                               faultResumeAsksNoRole,
	"a person's later halt is not theirs":                     faultFirstHaltStays,
	"a halted computer starts processes":                      faultHaltedComputerStarts,
	"a start from before a halt is done":                      faultStartsWithAnOldEpoch,
	"input is taken under a halt":                             faultInputUnderAHalt,
	"signals are taken under a halt":                          faultSignalsUnderAHalt,
	"a halt ends a person's process":                          faultHaltEndsAPersonsProcess,
	"the computer's resume ends a session's halt":             faultComputerResumeEndsAll,
	"a sleep ends a halt":                                     faultSleepEndsAHalt,
	"a halt is not asked for":                                 faultHaltIsNotAsked,
	"a resume is not asked for":                               faultResumeIsNotAsked,
	"processes are not asked for":                             faultProcessIsNotAsked,
	"a renewal asks for no role":                              faultRenewalAsksNoRole,
	"no answer hides a refusal":                               faultNoAnswerHidesARefusal,
	"another caller's output is read":                         faultReadsOthersProcesses,
	"another caller's process takes input":                    faultWritesToOthersProcesses,
	"an expired lease leaves its process":                     faultExpiredLeaseLeavesItsProcess,
	"media goes on with an expired credential":                faultMediaOutlivesTheCredential,
	"a signal needs no lease":                                 faultSignalNeedsNoLease,
	"a message has no bound":                                  faultTakesAnyLength,
	"a media connection opens with any length":                faultTakesAnyOpening,
	"one caller's processes fill the computer":                faultCountsEverybodysProcesses,
	"agents' processes take a person's room":                  faultAgentsTakeAPersonsRoom,
	"a renewal forgets the role the upgrade named":            faultForgetsTheNamedRole,
	"input from before a halt is taken":                       faultInputOfAnOldEpoch,
	"output is read with no lease":                            faultReadNeedsNoLease,
	"input needs no lease":                                    faultInputNeedsNoLease,
	"processes are listed with no lease":                      faultListNeedsNoLease,
	"a wake forgets whom a halt ends":                         faultWakeForgetsAHalt,
	"a sleeping computer's process ends at once":              faultEndsTheSleeping,
	"the kept session ends before the role is allowed":        faultReplacesBeforeTheRole,
	"a pool of an expired lease is free":                      faultExpiredPoolIsFree,
	"a caller has three pools":                                faultGivesThreePools,
	"kept pools have no bound in a minute":                    faultKeptPoolsWithoutEnd,
	"a halt waits for the request before it":                  faultHaltWaitsItsTurn,
	"a resume undoes a later halt":                            faultResumeUndoesALaterHalt,
	"a halt ends what a session only attached to":             faultHaltEndsWhatIsOnlyAttached,
	"a halt leaves what a session took over":                  faultHaltLeavesWhatWasTakenOver,
	"a caller's processes of both roles are counted together": faultCountsBothRolesTogether,
	"a session's resume undoes a later halt":                  faultResumeUndoesALaterSessionHalt,
	"a resume overtakes the halt before it":                   faultResumeOvertakesItsHalt,
	"a session counts only once it is open":                   faultCountsASessionLate,
	"a sleeping computer starts a process":                    faultStartsAsleep,
	"an acquire does not wake the computer":                   faultAcquireDoesNotWake,
	"a bound token is taken as a bearer token":                faultTakesABoundBearer,
	"a proof is taken for any host":                           faultTakesAProofForAnyHost,
	"the pointer needs a frame":                               faultPointsInAFrameAlone,
}

func init() {
	for f := faultLeaseNeverEnds; f <= faultPointsInAFrameAlone; f++ {
		found := false
		for _, named := range faultNames {
			found = found || named == f
		}
		if !found {
			panic("fault " + strconv.Itoa(int(f)) + " has no name")
		}
	}
}
