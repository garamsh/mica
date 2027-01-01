// Command waylandwindow is a program with a window over the whole screen of the Wayland compositor
// WAYLAND_DISPLAY names. Each click changes the colour of a square around it, and each key that of the
// lower half. With the path of a file it keeps there how many keys and how many buttons are down in it.
package main

import (
	"fmt"
	"image"
	"os"
	"time"

	"github.com/garamsh/mica/e2e/waylandwindowold"
)

// square is the side of a click's.
const square = 8

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(files []string) error {
	events := make(chan any, 64)
	window, err := waylandwindow.Open("", func(event any) { events <- event })
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := write(file, window); err != nil {
			return err
		}
		go keep(file, window)
	}
	go paint(window, events)
	fmt.Println("shown")
	return window.Wait()
}

// paint shows each click and each key in a colour of its own: a step of 0x35 in green is seen in H.264 too.
func paint(window *waylandwindow.Window, events <-chan any) {
	var clicks, keys uint32
	for event := range events {
		switch e := event.(type) {
		case waylandwindow.Button:
			if e.Down {
				clicks++
				at := image.Pt(e.X-square/2, e.Y-square/2)
				_ = window.Draw(clicks*0x3500&0xff00|0xff, image.Rectangle{Min: at, Max: at.Add(image.Pt(square, square))})
			}
		case waylandwindow.Key:
			keys++
			width, height := window.Size()
			_ = window.Draw(keys*0x3500&0xff00|0xff0000, image.Rect(0, height/2, width, height))
		}
	}
}

func write(file string, window *waylandwindow.Window) error {
	next := file + ".next"
	if err := os.WriteFile(next, fmt.Appendln(nil, len(window.Keys()), len(window.Buttons())), 0o600); err != nil {
		return err
	}
	return os.Rename(next, file)
}

func keep(file string, window *waylandwindow.Window) {
	for window.Sync() == nil {
		if err := write(file, window); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
