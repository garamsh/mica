package computerfake

// fault is a way this package's tests break the computer, to see the conformance suite fail it.
type fault int

const (
	faultLeaseNeverEnds fault = iota + 1
	faultWakeKeepsGeneration
	faultRepeatsAKey
	faultTakesLateActions
	faultTakesStaleObservations
	faultNeedsNoObservation
	faultIgnoresUnknownFields
	faultLastClientWins
	faultPersonDoesNotTakeOver
	faultKeepsKeysHeld
	faultHaltKeepsEpoch
	faultHaltLeavesExec
	faultAgentResumesAPersonsHalt
	faultRenewalAsksNobody
	faultRoleIsNotAsked
	faultWritesHeldSlots
	faultPoolIsWritable
	faultKeepsPoolForNewReaders
	faultQueueGrows
	faultStartsAKeyTwice
	faultShowsOthersProcesses
	faultWritesInputTwice
	faultEndsTwice
	faultSaysHostForGuest
	faultTakesAnyProof
	faultDeviceEndKeepsGeneration
	faultHaltLeavesDetached
	faultForgetsObservations
	faultSessionNeedsNoRenewal
	faultTakesAnExpiredCredential
	faultTakesBothRoles
	faultBoundsNothing
	faultLetsPagesIn
	faultNewMediaBeginsAnywhere
	faultKeepsNoRoomForAPerson
	faultAnyLeaseEndLetsGo
	faultSilentStopIsCancelled
	faultEndsASessionUntold
)
