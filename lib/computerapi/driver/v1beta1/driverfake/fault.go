package driverfake

// fault is a way this package's tests break the driver, to see the conformance suite fail it.
type fault int

const (
	faultKeepsTheOldHost fault = iota + 1
	faultKeepsHeldWithoutHost
	faultStopWaits
	faultStopKeepsHeld
	faultDoesAnOldEpoch
	faultIgnoresSilence
	faultEndsTwice
	faultDoesALateAction
	faultHidesWhatWasDone
	faultObservesUnasked
	faultNamesNoAction
	faultWritesHeldSlots
	faultSplitsARedraw
	faultIgnoresSendWhole
	faultIgnoresUnknownFields
	faultActsWithoutStop
	faultOldPairEndsTheNew
	faultNamesNoAnswer
	faultForgetsTrees
	faultCutsNoTree
	faultForgetsOldPairs
	faultLetsGoForTheNextHost
	faultSaysNeutralAndHolds
	faultSaysNeutralFirst
	faultOutlivesItsStop
	faultTakesAnyLength
	faultStartsWithoutMemory
	faultNamesNoEpoch
	faultDeclaresAShortSilence
	faultDeclaresALongSide
	faultNamesTooMany
	faultCountsEveryChannel
	faultNamesNoParent
)
