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
	*screen
	env []string
}

func startDesktop(t *testing.T) *desktop {
	t.Helper()
	s := startScreen(t)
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
	d := &desktop{screen: s, env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "MICA_ELEMENTS_RUN=" + dir, "DISPLAY=" + s.display,
		"AT_SPI_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "bus"), "GNOME_ACCESSIBILITY=1", "GSK_RENDERER=cairo", "GTK_THEME=Adwaita",
	}}
	d.start("../../plugins/elements/mica-elements/bus")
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
	h := drive(d.t, elements, d.env...).open(d.t, elements)
	h.send(&driverv1alpha1.HostMessage{Message: &driverv1alpha1.HostMessage_Watch{Watch: &driverv1alpha1.Watch{
		Watch: &driverv1alpha1.Watch_Elements{Elements: &elementsv1alpha1.Watch{}},
	}}})
	return h
}

// tree waits for a tree that is as asked, and answers its number too.
func (h *host) tree(what string, is func(*elementsv1alpha1.Tree) bool) (*elementsv1alpha1.Tree, uint64) {
	h.t.Helper()
	var last *elementsv1alpha1.Tree
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); {
		e := h.receive().GetEvent()
		if last = e.GetTree(); last != nil && is(last) {
			return last, e.GetSequence()
		}
	}
	require.Fail(h.t, "no tree came", "%s; the last was %v", what, last)
	return nil, 0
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

func (h *host) acts(tree uint64, node uint32, a *elementsv1alpha1.Action) *driverv1alpha1.ActionEnd {
	h.t.Helper()
	a.Node = node
	return h.end(h.perform(&driverv1alpha1.Perform{Action: &driverv1alpha1.Perform_Elements{Elements: &driverv1alpha1.ElementsAction{Tree: tree, Action: a}}}))
}

func TestTheElementsPassTheSuite(t *testing.T) {
	d := startDesktop(t)
	w := d.show("3", 0, 0)
	drivertest.Run(t, drivertest.Config{
		Kind: elements, Dial: drive(t, elements, d.env...).dial,
		Change: func() { w.do("change") }, Fill: func() { w.do("fill") },
	})
}

const magenta = 0xff00ff

// What the screen shows of a program is in the tree, where its picture shows it, and nothing else is.
func TestTheElementsAreWhereThePictureShowsThem(t *testing.T) {
	for _, gtk := range []string{"3", "4"} {
		t.Run("GTK "+gtk, func(t *testing.T) {
			d := startDesktop(t)
			w := d.show(gtk, 120, 60)
			w.do("secret")
			h := d.watch()
			tree, number := h.tree("one with both fields", func(tree *elementsv1alpha1.Tree) bool {
				return node(tree, "button", "Press") != nil && len(fields(tree)) == 2
			})
			press := node(tree, "button", "Press")
			painted, told := d.painted(magenta), press.GetBounds()
			assert.Equal(t, [2]uint32{painted.GetWidth(), painted.GetHeight()}, [2]uint32{told.GetWidth(), told.GetHeight()})
			if gtk == "3" {
				assert.Equal(t, rect(painted), rect(told))
			}
			// GTK 4 tells the place of what is inside an element's border and padding.
			assert.Equal(t, uint32(magenta), d.colour(told.GetX()+told.GetWidth()/2, told.GetY()+told.GetHeight()/2))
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

			assert.Equal(t, driverv1alpha1.Outcome_OUTCOME_DONE, h.acts(number, press.GetId(), &elementsv1alpha1.Action{Action: &elementsv1alpha1.Action_Invoke{Invoke: &elementsv1alpha1.Invoke{}}}).GetOutcome())
			w.hears("pressed")
			w.do("change")
			h.tree("one with the new text", func(tree *elementsv1alpha1.Tree) bool {
				return slices.ContainsFunc(tree.GetNodes(), func(n *elementsv1alpha1.Node) bool { return n.GetName() == "says 1" })
			})
		})
	}
}
