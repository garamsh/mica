//go:build chrome_real

package screen_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computerfake"
)

func TestChromeShowsTheScreenAndWorksIt(t *testing.T) {
	x := serve(t, computerfake.Options{})
	b := openBrowser(t, x.url)
	grey, blue, green := [3]int{0x40, 0x40, 0x40}, [3]int{0x20, 0x20, 0x80}, [3]int{0x20, 0x80, 0x20}
	b.colour(2, 2, grey)
	b.colour(24, 40, blue)
	b.eval("var sent = []; { const send = socket.send.bind(socket); socket.send = (m) => { sent.push(JSON.parse(m)); send(m); }; }", nil)

	// A place is found on a page smaller than the screen too. The fake's button changes when it is scrolled.
	b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 160, "height": 200, "deviceScaleFactor": 1, "mobile": false}, nil)
	b.mouse("mouseWheel", 10, 34, map[string]any{"deltaX": 50, "deltaY": 100})
	b.colour(24, 40, green)
	var scrolled []struct {
		Seen, Right, Up int
	}
	b.eval("sent", &scrolled)
	require.Len(t, scrolled, 1)
	// Down on the page and to its right are the other way round, and a notch is about 100 pixels.
	assert.Equal(t, []int{60, -120}, []int{scrolled[0].Right, scrolled[0].Up})
	assert.Positive(t, scrolled[0].Seen)
	b.eval("sent = []", nil)

	agent := x.other()
	b.mouse("mousePressed", 9, 33, map[string]any{"button": "right", "clickCount": 1})
	agent.held(0x111)
	b.mouse("mouseReleased", 9, 33, map[string]any{"button": "right", "clickCount": 1})
	agent.held()
	var moved []struct{ Seen int }
	b.eval("sent", &moved)
	assert.Greater(t, moved[0].Seen, scrolled[0].Seen, "the picture is another since")

	b.eval("sent = []", nil)
	b.key("keyDown", "KeyA", "a")
	b.key("keyDown", "KeyA", "a")
	var downs int
	b.eval("sent.length", &downs)
	assert.Equal(t, 1, downs, "it repeats while it is held")
	b.key("keyUp", "KeyA", "a")
	b.key("keyDown", "KeyA", "A")
	b.key("keyUp", "KeyA", "A")
	b.call("Input.imeSetComposition", map[string]any{"text": "하", "selectionStart": 1, "selectionEnd": 1}, nil)
	b.key("rawKeyDown", "KeyS", "ㄴ")
	b.call("Input.imeSetComposition", map[string]any{"text": "한", "selectionStart": 1, "selectionEnd": 1}, nil)
	b.call("Input.insertText", map[string]any{"text": "한"}, nil)
	b.until("forget what was entered", func() (is bool) { b.eval(`keys.value === ""`, &is); return is })
	b.call("Input.insertText", map[string]any{"text": " "}, nil)
	x.shows("aA한 ")

	// A key that is down as the person leaves the page is let go, so that it can go down again.
	b.key("keyDown", "KeyB", "b")
	b.eval(`window.dispatchEvent(new Event("blur"))`, nil)
	b.key("keyDown", "KeyB", "b")
	x.shows("aA한 bb")

	var said string
	b.eval("said.textContent", &said)
	assert.Empty(t, said)

	x.computer.Close()
	b.until("say that the session is over", func() bool {
		b.eval("said.textContent", &said)
		return strings.HasPrefix(said, "The session is over: ")
	})
}

// colour waits until the picture has about the colour at a place.
func (b *browser) colour(x, y int, want [3]int) {
	b.t.Helper()
	b.until(fmt.Sprintf("show about %v at %d, %d", want, x, y), func() bool {
		var got [3]int
		b.eval(fmt.Sprintf("canvas.width ? [...draw.getImageData(%d, %d, 1, 1).data].slice(0, 3) : [0, 0, 0]", x, y), &got)
		for i := range want {
			if max(got[i]-want[i], want[i]-got[i]) > 6 {
				return false
			}
		}
		return true
	})
}
