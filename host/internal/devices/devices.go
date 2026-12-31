// Package devices is what the sessions of a computer ask of the side that talks to its drivers, and
// what that side tells them (docs/architecture/device-driver.md §Who reads the guest's messages).
// Sessions, leases and roles are the caller's; connections to the guest, its memory and the epoch of
// each device are the implementation's. A device is named by its capability, such as
// "monitor/v1alpha1".
//
// An implementation reads the guest in a process of the computer's own and is itself in mica-node.
// It trusts neither: before a Listener or a watch is given anything, it has checked, on mica-node's
// side, the length of the message, that each number names something that is there, that a frame's
// rows fit its slot, and that a pool is as large as its slots and sealed. When a check fails it ends
// the process. When the process is gone, for whatever reason, every device is Down until it was
// started again; when mica-node is gone the process ends too.
package devices

import (
	"context"
	"errors"
	"os"
	"time"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	microphonev1alpha1 "github.com/garamsh/mica/lib/computerapi/microphone/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	speakerv1alpha1 "github.com/garamsh/mica/lib/computerapi/speaker/v1alpha1"
)

var (
	// ErrDown is a device whose driver ended and is not there again, or an action that came while the
	// Listener was being told of a change; DEVICE_DOWN to a client.
	ErrDown = errors.New("the device's driver is down")
	// ErrLimit is a pool above what its caller, or all callers, may have, or one too many in a minute;
	// LIMIT to a client.
	ErrLimit = errors.New("the caller's pools would hold too much memory")
	// ErrFormat is a watch that names no format the device has.
	ErrFormat = errors.New("the device has none of the formats")
	// ErrBusy is an action or a piece of sound that came while too much waits for the driver, and
	// ErrTooLong one that is too long for one message to it; nothing was done with either.
	ErrBusy    = errors.New("the device has too much to do")
	ErrTooLong = errors.New("it is too long for one message to the device")
)

// Computer is the devices of one computer. An implementation is made with its Listener. Every method,
// and those of a watch, may be called at the same time as any other. Neutral and Close wait for calls
// of the Listener, so a caller holds no lock then that its Listener takes; no other method waits so.
type Computer interface {
	// Capabilities describes the devices that are turned on, also one whose driver is being started
	// again.
	Capabilities() []*computerv1alpha1.Capability

	// Perform hands an action to its device and does not wait for it. Every action it took has one
	// Listener.Ended; one it refuses, as with ErrDown, has none. The caller checked the action, keeps
	// the order and the bound of the queue, and gives each a new ID.
	//
	// From the moment the implementation knows of a Down, an Up or a Resized until the Listener's
	// call for it has returned, every action is refused with ErrDown, so that none made for the old
	// screen reaches the new one. The caller compares the generation and calls Perform under the lock
	// it raises the generation with.
	Perform(Action) error
	// Cancel asks that an action stop; its end shows whether it came in time.
	Cancel(id uint64)
	// Sound gives samples to a Speak that Perform took, or answers ErrBusy or ErrTooLong.
	Sound(id uint64, sound *microphonev1alpha1.Sound) error
	// Neutral has the device let everything go. It returns when every action given to it before has
	// ended, by a driver's answer or, after a second without one, by taking the driver as ended.
	// An action for the device that comes while it runs is refused with ErrDown, and those given after
	// it returns are taken as before. confirmed is false when no driver answered.
	// The process takes a silent driver as ended. mica-node's side measures too, and ends the process
	// itself when that has not answered after a second and a half, so one that hangs or was broken
	// into cannot hold up the answer.
	Neutral(ctx context.Context, capability string) (confirmed bool, err error)
	// Hold says whether a client controls the device now. While one does, its driver is told that
	// the host is alive.
	Hold(capability string, held bool)

	// WatchMonitor, WatchSpeaker and WatchElements begin a watch, which goes on until its Close or
	// Close of the computer, through sleep too. A device observes only while it is watched.
	WatchMonitor(MonitorOptions, func(Frame)) (MonitorWatch, error)
	WatchSpeaker(*speakerv1alpha1.Format, func(*speakerv1alpha1.Sound)) (Watch, error)
	WatchElements(func(Tree)) (Watch, error)

	// Unchanged answers whether the pixels of area are now as Frame.Picture showed them. known is
	// false when the record does not go back so far.
	Unchanged(picture uint64, area *monitorv1alpha1.Rect) (same, known bool)

	// SessionEnded says that a session is over, so the pools it closed count against its Caller no
	// longer. It is called once, after every watch of the session was closed; a WatchMonitor for that
	// session that comes later is refused.
	SessionEnded(session string)

	// Close ends every watch and the computer's process, and returns when the process is gone. The
	// Listener is told nothing after it.
	Close()
}

// Action is one action for a device.
type Action struct {
	Capability string
	// ID is higher than every one before it on this computer.
	ID uint64
	// Expires is when it may no longer begin.
	Expires time.Time
	// Request holds the action of the capability. Its positions are pixels of the screen now. Its
	// lease, key, epoch, observation and expiry are the caller's to check and are not read.
	Request *computerv1alpha1.Act
	// Tree is Tree.ID of the tree an action on an element names a node of.
	Tree uint64
}

// Listener is told what happens to a computer's devices. The calls come one at a time and in order,
// and must not wait: a caller that needs time keeps what it was told. Down, Up and Resized have
// returned before a watch is given a frame or a tree made after the change they tell of.
type Listener interface {
	// Progressed and Ended tell of an action. What applied says is the guest's word.
	Progressed(id uint64, applied *driverv1alpha1.Applied)
	Ended(End)
	// State is a pointer's or a keyboard's, in the event the driver sent.
	State(capability string, e *driverv1alpha1.DriverEvent)
	// WentNeutral is a device that let everything go by itself. It takes no action until Neutral.
	WentNeutral(capability string)
	// Down comes after the Ended of every action of a device whose driver ended, and Up when it is
	// there again. The caller raises the generation at both. Watches go on: a monitor's has a new
	// pool and a whole frame after Up. A sleep is a Down of every device, and each has its Up once
	// its driver is connected again after the wake.
	Down(capability string)
	Up(capability string)
	// Resized is a screen that has another size. The caller raises the generation.
	Resized(*monitorv1alpha1.Size)
}

// End is the one end of an action.
type End struct {
	ID      uint64
	Outcome computerv1alpha1.Outcome
	Applied *driverv1alpha1.Applied
	Detail  string
	// FromGuest is false where the host knew the end by itself: an uncertain one, or one that
	// expired before the driver had it.
	FromGuest bool
}

// Watch is a watch that was begun.
type Watch interface {
	// Whole has the next frame or tree be a whole one, for a new generation or a new connection. No tree
	// comes that the driver made before it was asked.
	Whole()
	Close()
}

// MonitorOptions are what a watch of the monitor asks for.
type MonitorOptions struct {
	// Formats are in the client's order. Only a client on this host may be given FORMAT_XRGB8888,
	// which comes in a pool. A frame in FORMAT_H264 has its bytes, which every watch shares and none
	// changes, and one that is not whole is of the one before it: a watch gets each, from a whole one on.
	Formats []monitorv1alpha1.Format
	// Readers is how many slots the client holds at once, 1 or more; for a pool.
	Readers uint32
	// Caller is the subject and actor whose share of the memory a pool counts against, and Session
	// the session the watch is of. A pool that Close or SetReaders closed counts until SessionEnded,
	// however the lease of the watch ended, and a caller gets only so many new ones in a minute; past
	// either is ErrLimit.
	Caller  string
	Session string
	// ForPerson says that the session named the role person at its upgrade, which gets the pool that
	// is kept for one when the shares are used up. Such pools have a bound for each minute of their
	// own.
	ForPerson bool
}

// MonitorWatch is a watch of the monitor.
type MonitorWatch interface {
	Watch
	Format() monitorv1alpha1.Format
	// SetReaders makes a new pool and answers its ID, which the first frame in it has too. It answers
	// ErrLimit, or ErrDown while the monitor is down, and leaves the old one as it is. A watch in H.264
	// has none.
	SetReaders(readers uint32) (pool uint64, err error)
	// Behind is Whole for a client that was only slow and was not given a frame in H.264. The encoder is
	// shared by every watch, so such a one is made at most once a second. A frame in a pool is whole.
	Behind()
	// Release gives a slot back. One of a pool that is closed does nothing.
	Release(pool uint64, slot uint32)
}

// Pool is sealed memory a client may map and not write.
type Pool struct {
	ID        uint64
	Slots     uint32
	SlotBytes uint64
	// File stays the implementation's. It is open for as long as frames name the pool; a caller that
	// needs it longer duplicates it in the callback.
	File *os.File
}

// Frame is one picture of a watch.
type Frame struct {
	// Picture is higher than that of every picture before it on this computer, in every watch. It
	// is what Unchanged takes.
	Picture uint64
	// Pool is set on the first frame in a pool, which takes the place of the one before it.
	Pool *Pool
	// Message is as a client gets it. Its slot was copied from the guest's memory and checked. What
	// is in H.264 nobody checked, and only a client decodes it.
	Message *monitorv1alpha1.Frame
	// After are the IDs of the actions done since the frame before it. When Before is not 0 there were
	// more, and the frame shows every action with a lower ID that has ended too.
	After  []uint64
	Before uint64
	// GuestNs is the guest's clock.
	GuestNs uint64
}

// Tree is one tree of the elements.
type Tree struct {
	ID uint64
	// Picture is the Frame.Picture of what the monitor showed when the reading of the tree began, for
	// Unchanged. It is 0 where nobody watched the monitor then.
	Picture uint64
	// Message is shared by every watch, so nobody changes it.
	Message *elementsv1alpha1.Tree
	// After and Before are as a Frame's.
	After   []uint64
	Before  uint64
	GuestNs uint64
}
