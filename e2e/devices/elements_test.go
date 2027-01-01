//go:build devices_real

package devices

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/driver/v1alpha1/drivertest"
	elementsv1alpha1 "github.com/garamsh/mica/lib/computerapi/elements/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

const elements = computerapi.CapabilityElements

// desktop is an X screen with an accessibility bus of the elements plugin.
type desktop struct {
	*xScreen
	env []string
	bus *exec.Cmd
}

func startDesktop(t *testing.T) *desktop {
	t.Helper()
	s := startXScreen(t)
	// The programs have the screen to themselves.
	require.NoError(t, xproto.UnmapWindowChecked(s.conn, s.window).Check())
	// A socket's path is at most 107 bytes, and a test's own directory may be longer.
	dir, err := os.MkdirTemp("", "elm")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	// The bus runs as long as someone holds this lock, as the plugin's driver does.
	lock, err := os.Create(filepath.Join(dir, "driver"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })
	require.NoError(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_SH))
	d := &desktop{xScreen: s, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "MICA_ELEMENTS_RUN=" + dir, "DISPLAY=" + s.display,
		"AT_SPI_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "bus"), "GNOME_ACCESSIBILITY=1", "GSK_RENDERER=cairo", "GTK_THEME=Adwaita",
	}}
	d.bus = d.start("../../plugins/elements/mica-elements/bus")
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "bus")); return err == nil }, 10*time.Second, 5*time.Millisecond,
		"the tests need dbus-daemon and at-spi2-core")
	return d
}

// start runs a program of the desktop until the test ends.
func (d *desktop) start(name string, args ...string) *exec.Cmd {
	d.t.Helper()
	p := exec.Command(name, args...)
	p.Env, p.Stderr = d.env, os.Stderr
	p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(d.t, p.Start(), name)
	d.t.Cleanup(func() {
		_ = syscall.Kill(-p.Process.Pid, syscall.SIGTERM)
		_ = p.Wait()
	})
	return p
}

// window is a running e2e/testdata/elements/window.py.
type window struct {
	t    *testing.T
	says *bufio.Scanner
	asks io.Writer
}

// show runs the program with a version of GTK, its window at the place.
func (d *desktop) show(gtk string, x, y int) *window {
	d.t.Helper()
	python := os.Getenv("PYTHON")
	if python == "" {
		python = "/usr/bin/python3"
	}
	p := exec.Command(python, "../testdata/elements/window.py", gtk, fmt.Sprint(x), fmt.Sprint(y))
	p.Env, p.Stderr = d.env, os.Stderr
	asks, err := p.StdinPipe()
	require.NoError(d.t, err)
	out, err := p.StdoutPipe()
	require.NoError(d.t, err)
	require.NoError(d.t, p.Start())
	d.t.Cleanup(func() {
		_ = p.Process.Kill()
		_ = p.Wait()
	})
	w := &window{d.t, bufio.NewScanner(out), asks}
	w.hears("shown")
	return w
}

func (w *window) hears(line string) {
	w.t.Helper()
	require.True(w.t, w.says.Scan(), "the program ended before it said %q: it needs python3-gi with GTK 3 and 4", line)
	require.Equal(w.t, line, w.says.Text())
}

func (w *window) do(what string) {
	w.t.Helper()
	_, err := fmt.Fprintln(w.asks, what)
	require.NoError(w.t, err)
}

// watch opens the elements and turns the watch on.
func (d *desktop) watch() *host {
	d.t.Helper()
	h := drive(d.t, nil, elements, d.env...).open(d.t, elements)
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{
		Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}},
	}}})
	return h
}

// tree waits for a tree that is as asked, and answers its number too.
func (h *host) tree(what string, is func(*elementsv1alpha1.Tree) bool) (*elementsv1alpha1.Tree, uint64) {
	h.t.Helper()
	var last *elementsv1alpha1.Tree
	over := time.AfterFunc(45*time.Second, func() { _ = h.actions.Close() })
	defer over.Stop()
	for {
		if len(h.events) == 0 {
			m := &driverv1alpha1.DriverMessage{}
			_, err := h.actions.Receive(m)
			require.NoError(h.t, err, "waited for %s; the last tree was %v", what, last)
			h.events = append(h.events, m.GetEvent())
		}
		e := h.events[0]
		h.events = h.events[1:]
		if tree := e.GetTree(); tree != nil {
			if last = tree; is(last) {
				return last, e.GetSequence()
			}
		}
	}
}

// node answers the node of a role and a name.
func node(tree *elementsv1alpha1.Tree, role, name string) *elementsv1alpha1.Node {
	for _, n := range tree.GetNodes() {
		if n.GetRole() == role && n.GetName() == name {
			return n
		}
	}
	return nil
}

// painted answers the part of the screen that has the colour, which no other pixel has.
func (d *desktop) painted(colour uint32) *monitorv1alpha1.Rect {
	d.t.Helper()
	picture, err := xproto.GetImage(d.conn, xproto.ImageFormatZPixmap, xproto.Drawable(d.root), 0, 0, screenWidth, screenHeight, ^uint32(0)).Reply()
	require.NoError(d.t, err)
	left, top, right, bottom := screenWidth, screenHeight, 0, 0
	for i := range screenWidth * screenHeight {
		p := picture.Data[4*i:]
		if uint32(p[0])|uint32(p[1])<<8|uint32(p[2])<<16 == colour {
			x, y := i%screenWidth, i/screenWidth
			left, top, right, bottom = min(left, x), min(top, y), max(right, x+1), max(bottom, y+1)
		}
	}
	if right == 0 {
		return &monitorv1alpha1.Rect{}
	}
	return &monitorv1alpha1.Rect{X: uint32(left), Y: uint32(top), Width: uint32(right - left), Height: uint32(bottom - top)}
}

// colour answers the pixel of the screen.
func (d *desktop) colour(x, y uint32) uint32 {
	d.t.Helper()
	picture, err := xproto.GetImage(d.conn, xproto.ImageFormatZPixmap, xproto.Drawable(d.root), int16(x), int16(y), 1, 1, ^uint32(0)).Reply()
	require.NoError(d.t, err)
	return uint32(picture.Data[0]) | uint32(picture.Data[1])<<8 | uint32(picture.Data[2])<<16
}

// windows answers the windows that are shown, the lowest first.
func (d *desktop) windows() (shown []xproto.Window) {
	d.t.Helper()
	tree, err := xproto.QueryTree(d.conn, d.root).Reply()
	require.NoError(d.t, err)
	for _, w := range tree.Children {
		a, err := xproto.GetWindowAttributes(d.conn, w).Reply()
		if err == nil && a.MapState == xproto.MapStateViewable && a.Class == xproto.WindowClassInputOutput {
			shown = append(shown, w)
		}
	}
	return shown
}

func fields(tree *elementsv1alpha1.Tree) (all []*elementsv1alpha1.Node) {
	for _, n := range tree.GetNodes() {
		if n.GetRole() == "textbox" {
			all = append(all, n)
		}
	}
	return all
}

func rect(r *monitorv1alpha1.Rect) [4]uint32 {
	return [4]uint32{r.GetX(), r.GetY(), r.GetWidth(), r.GetHeight()}
}

func on(tree uint64, node uint32, a *elementsv1alpha1.Action) *driverv1alpha1.Perform {
	a.Node = node
	return &driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: tree, Action: a}}}
}

func invoking() *elementsv1alpha1.Action {
	return &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_Invoke{Invoke: &elementsv1alpha1.Invoke{}}}
}

func focusing() *elementsv1alpha1.Action {
	return &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_Focus{Focus: &elementsv1alpha1.Focus{}}}
}

func setting(value string) *elementsv1alpha1.Action {
	return &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_SetValue{SetValue: &elementsv1alpha1.SetValue{Value: value}}}
}

func says(tree *elementsv1alpha1.Tree, text string) bool {
	return slices.ContainsFunc(tree.GetNodes(), func(n *elementsv1alpha1.Node) bool { return n.GetName() == text })
}

func TestTheElementsPassTheSuite(t *testing.T) {
	t.Parallel()
	d := startDesktop(t)
	w := d.show("3", 0, 0)
	drivertest.Run(t, drivertest.Config{
		Kind: elements, Dial: drive(t, nil, elements, d.env...).dial,
		Change: func() { w.do("change") }, Fill: func() { w.do("fill") },
	})
}

const magenta = 0xff00ff

// What the screen shows of a program is in the tree, where its picture shows it, and nothing else is.
func TestTheElementsAreWhereThePictureShowsThem(t *testing.T) {
	t.Parallel()
	for _, gtk := range []string{"3", "4"} {
		t.Run("GTK "+gtk, func(t *testing.T) {
			t.Parallel()
			d := startDesktop(t)
			w := d.show(gtk, 120, 60)
			w.do("secret")
			h := d.watch()
			// A tree that is read while GTK makes room for the second field has the button where it was.
			tree, number := h.tree("one with both fields and the button where it is painted", func(tree *elementsv1alpha1.Tree) bool {
				press := node(tree, "button", "Press")
				if press == nil || len(fields(tree)) != 2 {
					return false
				}
				at := press.GetBounds()
				// GTK 4 tells the place of what is inside an element's border and padding.
				return d.colour(at.GetX()+at.GetWidth()/2, at.GetY()+at.GetHeight()/2) == magenta
			})
			press := node(tree, "button", "Press")
			painted, told := d.painted(magenta), press.GetBounds()
			assert.Equal(t, [2]uint32{painted.GetWidth(), painted.GetHeight()}, [2]uint32{told.GetWidth(), told.GetHeight()})
			if gtk == "3" {
				assert.Equal(t, rect(painted), rect(told))
			}
			assert.NotZero(t, tree.GetReadNs())
			assert.True(t, node(tree, "button", "Unusable").GetDisabled())
			assert.False(t, press.GetDisabled())
			assert.Equal(t, "false", node(tree, "checkbox", "Check").GetValue())
			var said []string
			for i, n := range tree.GetNodes() {
				assert.Equal(t, uint32(i+1), n.GetId())
				assert.Less(t, n.GetParent(), n.GetId())
				said = append(said, n.GetName(), n.GetValue())
			}
			all := strings.Join(said, "\n")
			assert.Contains(t, all, "says 0")
			assert.Contains(t, said, "row 0")
			for _, hidden := range []string{"not shown", "secret", "row 99", "•", "●"} {
				assert.NotContains(t, all, hidden)
			}

			h.done(on(number, press.GetId(), invoking()))
			w.hears("pressed")
			w.do("change")
			h.tree("one with the new text", func(tree *elementsv1alpha1.Tree) bool { return says(tree, "says 1") })
		})
	}
}

func TestAnElementTakesAValueAndTheFocus(t *testing.T) {
	t.Parallel()
	for _, gtk := range []string{"3", "4"} {
		t.Run("GTK "+gtk, func(t *testing.T) {
			t.Parallel()
			d := startDesktop(t)
			w := d.show(gtk, 0, 0)
			w.do("secret")
			h := d.watch()
			tree, number := h.tree("one with both fields", func(tree *elementsv1alpha1.Tree) bool { return len(fields(tree)) == 2 })
			field, secret := fields(tree)[0].GetId(), fields(tree)[1].GetId()
			h.done(on(number, field, setting("a value of 한글")))
			h.tree("one with the value", func(tree *elementsv1alpha1.Tree) bool { return fields(tree)[0].GetValue() == "a value of 한글" })
			if gtk == "3" {
				h.done(on(number, secret, focusing()))
			} else {
				// GTK 4 gives nobody the focus this way.
				h.failed(on(number, secret, focusing()))
			}
			h.done(on(number, secret, setting("told to nobody")))
			w.do("change")
			tree, _ = h.tree("one with the focus moved", func(tree *elementsv1alpha1.Tree) bool {
				return says(tree, "says 1") && fields(tree)[1].GetFocused() == (gtk == "3")
			})
			assert.Equal(t, gtk == "4", fields(tree)[0].GetFocused())
			assert.Empty(t, fields(tree)[1].GetValue())

			bar := node(tree, "scrollbar", "")
			h.done(on(number, bar.GetId(), setting("340")))
			h.tree("one with the rows further down", func(tree *elementsv1alpha1.Tree) bool {
				return node(tree, "scrollbar", "").GetValue() == "340" && says(tree, "row 20") && !says(tree, "row 19")
			})
			h.failed(on(number, bar.GetId(), setting("far down")))

			label := tree.GetNodes()[1].GetId()
			h.failed(on(number, label, invoking()))
			h.failed(on(number, label, setting("a label takes none")))
			h.failed(on(number, uint32(len(tree.GetNodes())+100), invoking()))
			h.failed(on(number+1000, field, invoking()))
		})
	}
}

// A window is told of as the screen has it: at its new place once it moved, and without what another covers.
func TestTheTreeFollowsTheWindowsOfTheScreen(t *testing.T) {
	t.Parallel()
	d := startDesktop(t)
	d.show("3", 0, 0)
	h := d.watch()
	h.tree("one with the button", func(tree *elementsv1alpha1.Tree) bool { return node(tree, "button", "Press") != nil })
	first := d.windows()
	require.Len(t, first, 1)

	require.NoError(t, xproto.ConfigureWindowChecked(d.conn, first[0], xproto.ConfigWindowX|xproto.ConfigWindowY, []uint32{200, 100}).Check())
	h.tree("one with the button where it moved", func(tree *elementsv1alpha1.Tree) bool {
		press := node(tree, "button", "Press")
		return press != nil && rect(press.GetBounds()) == rect(d.painted(magenta))
	})

	// The second has the same title and size.
	w := d.show("3", 200, 100)
	w.do("change")
	covered := func(tree *elementsv1alpha1.Tree) bool { return says(tree, "says 1") && !says(tree, "says 0") }
	tree, number := h.tree("one of the window in front alone", covered)
	h.done(on(number, node(tree, "button", "Press").GetId(), invoking()))
	w.hears("pressed")

	require.NoError(t, xproto.ConfigureWindowChecked(d.conn, first[0], xproto.ConfigWindowStackMode, []uint32{xproto.StackModeAbove}).Check())
	h.tree("one of the window that is in front now", func(tree *elementsv1alpha1.Tree) bool { return says(tree, "says 0") && !says(tree, "says 1") })
}

// A program that hangs is left out, and holds nobody else up.
func TestAProgramThatHangsIsLeftOut(t *testing.T) {
	t.Parallel()
	d := startDesktop(t)
	hangs, goes := d.show("3", 0, 0), d.show("4", 0, 0)
	hangs.do("change")
	h := d.watch()
	h.tree("one of the program in front", func(tree *elementsv1alpha1.Tree) bool { return says(tree, "says 0") })
	hangs.do("hang")
	goes.do("change")
	tree, number := h.tree("one without the program that hangs", func(tree *elementsv1alpha1.Tree) bool { return says(tree, "says 1") })
	assert.Less(t, time.Duration(tree.GetReadNs()), 2*time.Second)
	assert.True(t, tree.GetCut(), "it says that a program is missing")
	h.done(on(number, node(tree, "button", "Press").GetId(), invoking()))
	goes.hears("pressed")
}

// A program that answers nothing for a while is left out, and read again once it answers.
func TestAProgramThatAnswersLateIsReadAgain(t *testing.T) {
	t.Parallel()
	d := startDesktop(t)
	// The one that stalls lies behind, to the side, so that the other covers none of its labels.
	stalls, goes := d.show("3", 300, 0), d.show("4", 0, 0)
	stalls.do("change")
	stalls.do("change")
	h := d.watch()
	h.tree("one of the program in front", func(tree *elementsv1alpha1.Tree) bool { return says(tree, "says 0") })
	stalls.do("stall")
	goes.do("change")
	h.tree("one without the program that stalls", func(tree *elementsv1alpha1.Tree) bool {
		return tree.GetCut() && says(tree, "says 1") && !says(tree, "says 2")
	})
	h.tree("one with it again", func(tree *elementsv1alpha1.Tree) bool { return !tree.GetCut() && says(tree, "says 2") })
}

func TestTheElementsEndWithTheirBus(t *testing.T) {
	t.Parallel()
	d := startDesktop(t)
	driver := drive(t, nil, elements, d.env...)
	h := driver.open(t, elements)
	require.NoError(t, d.bus.Process.Signal(syscall.SIGTERM))
	for {
		if _, err := h.actions.Receive(&driverv1alpha1.DriverMessage{}); err != nil {
			break
		}
	}
	require.Eventually(t, func() bool {
		said, err := os.ReadFile(driver.log)
		return err == nil && strings.Contains(string(said), "the accessibility bus: ")
	}, 5*time.Second, 5*time.Millisecond, "the driver says why it ends")
}

const page = `<!doctype html><title>A page</title><style>#press{position:absolute;left:203px;top:117px;width:91px;height:33px;border:0;border-radius:0;background:#f0f;color:#f0f}</style>
<button id=press onclick="document.getElementById('says').textContent='pressed'">Press</button><p id=says>says 0</p><input type=password value=hidden><input value=shown>
<div style="height:5000px"></div><p>far below</p>`

// A button of a page of each browser is where the picture shows it, and works. Neither browser's sandbox
// starts on every machine.
func TestTheElementsOfAPageAreWhereThePictureShowsThem(t *testing.T) {
	t.Parallel()
	for name, command := range map[string][]string{
		"Chrome":  {"google-chrome", "--no-first-run", "--no-default-browser-check", "--disable-gpu", "--no-sandbox", "--user-data-dir="},
		"Firefox": {"env", "MOZ_DISABLE_CONTENT_SANDBOX=1", "firefox", "--no-remote", "--profile"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := startDesktop(t)
			profile := t.TempDir()
			if last := len(command) - 1; strings.HasSuffix(command[last], "=") {
				command[last] += profile
			} else {
				command = append(command, profile)
			}
			file := filepath.Join(t.TempDir(), "page.html")
			require.NoError(t, os.WriteFile(file, []byte(page), 0o600))
			d.start(command[0], append(command[1:], "file://"+file)...)
			h := d.watch()
			tree, number := h.tree("one with the button and the field of the page", func(tree *elementsv1alpha1.Tree) bool {
				press := node(tree, "button", "Press")
				return press != nil && rect(press.GetBounds()) == rect(d.painted(magenta)) &&
					slices.ContainsFunc(tree.GetNodes(), func(n *elementsv1alpha1.Node) bool { return n.GetValue() == "shown" })
			})
			assert.False(t, says(tree, "far below"))
			for _, n := range tree.GetNodes() {
				assert.NotContains(t, n.GetValue(), "•")
				assert.NotContains(t, n.GetValue(), "hidden")
			}
			h.done(on(number, node(tree, "button", "Press").GetId(), invoking()))
			h.tree("one with what the button did", func(tree *elementsv1alpha1.Tree) bool { return says(tree, "pressed") })
		})
	}
}
