package driverfake

// Fault is a way a test breaks the driver.
type Fault = fault

// Break makes the driver have a fault.
func (d *Driver) Break(f Fault) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.faults[f] = true
}

// LastFault is the last there is, so a test can see that it names them all.
const LastFault = faultNamesNoParent

// The faults, for the test beside this file.
const (
	KeepsTheOldHost       = faultKeepsTheOldHost
	KeepsHeldWithoutHost  = faultKeepsHeldWithoutHost
	StopWaits             = faultStopWaits
	StopKeepsHeld         = faultStopKeepsHeld
	DoesAnOldEpoch        = faultDoesAnOldEpoch
	IgnoresSilence        = faultIgnoresSilence
	EndsTwice             = faultEndsTwice
	DoesALateAction       = faultDoesALateAction
	HidesWhatWasDone      = faultHidesWhatWasDone
	ObservesUnasked       = faultObservesUnasked
	NamesNoAction         = faultNamesNoAction
	WritesHeldSlots       = faultWritesHeldSlots
	SplitsARedraw         = faultSplitsARedraw
	IgnoresSendWhole      = faultIgnoresSendWhole
	IgnoresUnknownFields  = faultIgnoresUnknownFields
	ActsWithoutStop       = faultActsWithoutStop
	OldPairEndsTheNew     = faultOldPairEndsTheNew
	NamesNoAnswer         = faultNamesNoAnswer
	ForgetsTrees          = faultForgetsTrees
	CutsNoTree            = faultCutsNoTree
	ForgetsOldPairs       = faultForgetsOldPairs
	LetsGoForTheNextHost  = faultLetsGoForTheNextHost
	SaysNeutralAndHolds   = faultSaysNeutralAndHolds
	SaysNeutralFirst      = faultSaysNeutralFirst
	OutlivesItsStop       = faultOutlivesItsStop
	TakesAnyLength        = faultTakesAnyLength
	StartsWithoutMemory   = faultStartsWithoutMemory
	NamesNoEpoch          = faultNamesNoEpoch
	DeclaresAShortSilence = faultDeclaresAShortSilence
	DeclaresALongSide     = faultDeclaresALongSide
	NamesTooMany          = faultNamesTooMany
	CountsEveryChannel    = faultCountsEveryChannel
	NamesNoParent         = faultNamesNoParent
)
