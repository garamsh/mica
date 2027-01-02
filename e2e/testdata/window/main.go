// Command window is a program with a window over the whole X screen DISPLAY names, which has the keyboard's
// focus. Each click changes the colour of a square around it, and each key that of the lower half.
package main

import (
	"fmt"
	"os"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// square is the side of a click's.
const square = 8

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	conn, err := xgb.NewConn()
	if err != nil {
		return err
	}
	defer conn.Close()
	screen := xproto.Setup(conn).DefaultScreen(conn)
	window, err := xproto.NewWindowId(conn)
	if err != nil {
		return err
	}
	paint, err := xproto.NewGcontextId(conn)
	if err != nil {
		return err
	}
	// The window manager leaves alone a window that overrides it.
	err = xproto.CreateWindowChecked(conn, screen.RootDepth, window, screen.Root, 0, 0, screen.WidthInPixels, screen.HeightInPixels, 0,
		xproto.WindowClassInputOutput, screen.RootVisual, xproto.CwBackPixel|xproto.CwOverrideRedirect|xproto.CwEventMask,
		[]uint32{0, 1, xproto.EventMaskKeyPress | xproto.EventMaskButtonPress}).Check()
	if err != nil {
		return err
	}
	if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
		return err
	}
	if err := xproto.CreateGCChecked(conn, paint, xproto.Drawable(window), 0, nil).Check(); err != nil {
		return err
	}
	if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusPointerRoot, window, xproto.TimeCurrentTime).Check(); err != nil {
		return err
	}
	fmt.Println("shown")
	fill := func(colour uint32, x, y int16, width, height uint16) {
		xproto.ChangeGC(conn, paint, xproto.GcForeground, []uint32{colour})
		xproto.PolyFillRectangle(conn, xproto.Drawable(window), paint, []xproto.Rectangle{{X: x, Y: y, Width: width, Height: height}})
	}
	// A step of 0x35 in green is seen in H.264 too.
	var clicks, keys uint32
	for {
		event, err := conn.WaitForEvent()
		switch e := event.(type) {
		case xproto.ButtonPressEvent:
			clicks++
			fill(clicks*0x3500&0xff00|0xff, e.EventX-square/2, e.EventY-square/2, square, square)
		case xproto.KeyPressEvent:
			keys++
			fill(keys*0x3500&0xff00|0xff0000, 0, int16(screen.HeightInPixels/2), screen.WidthInPixels, screen.HeightInPixels/2)
		case nil:
			return fmt.Errorf("the X screen: %w", err)
		}
	}
}
