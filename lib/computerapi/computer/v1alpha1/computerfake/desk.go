package computerfake

import (
	"hash/fnv"
	"slices"

	"github.com/garamsh/mica/lib/computerapi"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

// The sizes the monitor takes.
const (
	minSide   = 64
	maxWidth  = 1280
	maxHeight = 800
)

// The nodes of the desk's tree.
const (
	nodeRoot   = 1
	nodeText   = 2
	nodeButton = 3
	nodes      = 3
)

// keptChanges is how many changes of the picture are remembered.
const keptChanges = 256

// buttons are the evdev codes of a mouse's three.
var buttons = []uint32{0x110, 0x111, 0x112}

func validKey(code uint32) bool { return code > 0 && code < 0x100 }

type rect struct{ x, y, w, h int }

func (r rect) meets(o rect) bool {
	return r.x < o.x+o.w && o.x < r.x+r.w && r.y < o.y+o.h && o.y < r.y+r.h
}

type change struct {
	serial uint64
	at     rect
}

// desk is what the screen shows: a text field on top, a button below it, and a dot where a click
// was.
type desk struct {
	width, height int
	// pixels are blue, green, red and an unused byte each, rows from the top.
	pixels  []byte
	x, y    int
	held    []uint32
	keys    []uint32
	text    string
	pressed bool
	serial  uint64
	// began is the serial before the action under way.
	began   uint64
	changes []change
}

func (d *desk) init(width, height int) { d.resize(width, height) }

func (d *desk) size() *monitorv1alpha1.Size {
	return &monitorv1alpha1.Size{Width: uint32(d.width), Height: uint32(d.height)}
}

func (d *desk) position() *pointerv1alpha1.Position {
	return &pointerv1alpha1.Position{X: uint32(d.x), Y: uint32(d.y)}
}

func (d *desk) field() rect  { return rect{8, 8, d.width - 16, 16} }
func (d *desk) button() rect { return rect{8, 32, 40, 16} }

func (d *desk) begin() { d.began = d.serial }

func (d *desk) resize(width, height int) {
	d.width, d.height = width, height
	d.x, d.y = min(d.x, width-1), min(d.y, height-1)
	d.pixels = make([]byte, width*height*4)
	d.fill(rect{0, 0, width, height}, [3]byte{0x40, 0x40, 0x40})
	d.paint()
}

func (d *desk) fill(r rect, colour [3]byte) {
	for y := max(r.y, 0); y < min(r.y+r.h, d.height); y++ {
		for x := max(r.x, 0); x < min(r.x+r.w, d.width); x++ {
			copy(d.pixels[(y*d.width+x)*4:], colour[:])
		}
	}
	d.serial++
	d.changes = append(d.changes, change{d.serial, r})
	if len(d.changes) > keptChanges {
		d.changes = d.changes[1:]
	}
}

// paint draws the text field, whose colour is its text's, and the button.
func (d *desk) paint() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(d.text))
	sum := h.Sum32()
	d.fill(d.field(), [3]byte{byte(sum), byte(sum >> 8), byte(sum >> 16)})
	colour := [3]byte{0x80, 0x20, 0x20}
	if d.pressed {
		colour = [3]byte{0x20, 0x80, 0x20}
	}
	d.fill(d.button(), colour)
}

func (d *desk) write(text string) {
	d.text = text
	d.paint()
}

func (d *desk) press(code uint32, text string) {
	if slices.Contains(d.keys, code) {
		return
	}
	d.keys = append(d.keys, code)
	if text != "" {
		d.write(d.text + text)
	}
}

func (d *desk) click() {
	if (rect{d.x, d.y, 1, 1}).meets(d.button()) {
		d.pressed = !d.pressed
		d.paint()
		return
	}
	d.fill(rect{d.x, d.y, 2, 2}, [3]byte{byte(d.serial), 0xff, 0xff})
}

// letGo releases what the device capability holds.
func (d *desk) letGo(capability string) {
	switch capability {
	case computerapi.CapabilityPointer:
		d.held = nil
	case computerapi.CapabilityKeyboard:
		d.keys = nil
	}
}

// damage is what changed since begin.
func (d *desk) damage() []rect {
	var got []rect
	for _, c := range d.changes {
		if c.serial > d.began {
			got = append(got, c.at)
		}
	}
	return got
}

// changedSince answers whether r changed after serial, and true when it is too long ago to say.
func (d *desk) changedSince(serial uint64, r rect) bool {
	if len(d.changes) == keptChanges && d.changes[0].serial > serial+1 {
		return true
	}
	for _, c := range d.changes {
		if c.serial > serial && c.at.meets(r) {
			return true
		}
	}
	return false
}

func (d *desk) tree() *elementsv1alpha1.Tree {
	bounds := func(r rect) *monitorv1alpha1.Rect {
		return &monitorv1alpha1.Rect{X: uint32(r.x), Y: uint32(r.y), Width: uint32(r.w), Height: uint32(r.h)}
	}
	pressed := "false"
	if d.pressed {
		pressed = "true"
	}
	return &elementsv1alpha1.Tree{Nodes: []*elementsv1alpha1.Node{
		{Id: nodeRoot, Role: "application", Name: "desk", Bounds: bounds(rect{0, 0, d.width, d.height})},
		{Id: nodeText, Parent: nodeRoot, Role: "textbox", Name: "text", Value: d.text, Bounds: bounds(d.field()), Focused: true},
		{Id: nodeButton, Parent: nodeRoot, Role: "button", Name: "button", Value: pressed, Bounds: bounds(d.button())},
	}}
}
