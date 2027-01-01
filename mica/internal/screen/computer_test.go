//go:build computer_real

package screen_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// picture is the screen as the page shows it, 160 by 100 cells of grey: small enough to compare, and
// coarse enough that two encodings of one screen are the same picture.
type picture []int

const look = `(() => {
	const small = new OffscreenCanvas(160, 100).getContext("2d");
	small.drawImage(canvas, 0, 0, 160, 100);
	const c = small.getImageData(0, 0, 160, 100).data;
	return Array.from({ length: 160 * 100 }, (_, i) => Math.round((c[4 * i] + c[4 * i + 1] + c[4 * i + 2]) / 3));
})()`

// differs answers how many cells of two pictures are plainly not alike.
func (p picture) differs(from picture) int {
	n := 0
	for i := range p {
		if max(p[i]-from[i], from[i]-p[i]) > 24 {
			n++
		}
	}
	return n
}

// A line of Openbox's menu is more cells than apart, and the noise of an encoding fewer than alike.
const apart, alike = 60, 10

// shown waits until the page shows a picture that fits and stays, since a menu may be seen half drawn.
func (b *browser) shown(what string, fits func(picture) bool) picture {
	b.t.Helper()
	b.until("show the computer's screen", func() (is bool) { b.eval("canvas.width > 0", &is); return is })
	now, same := make(picture, 160*100), 0
	b.until("show "+what, func() bool {
		var next picture
		b.eval(look, &next)
		if same++; next.differs(now) > 0 {
			same = 0
		}
		now = next
		return same >= 10 && fits(now)
	})
	return now
}

func (b *browser) typed(code string) {
	b.t.Helper()
	b.key("rawKeyDown", code, code)
	b.key("keyUp", code, code)
}

func (b *browser) rightClick(x, y int) {
	b.t.Helper()
	click := map[string]any{"button": "right", "clickCount": 1}
	b.mouse("mouseMoved", x, y, nil)
	b.mouse("mousePressed", x, y, click)
	b.mouse("mouseReleased", x, y, click)
}

// computer opens the page that mica computer screen serves at SCREEN_ADDRESS.
func computer(t *testing.T) *browser {
	t.Helper()
	address := os.Getenv("SCREEN_ADDRESS")
	require.NotEmpty(t, address, "SCREEN_ADDRESS is the address mica computer screen printed")
	return openBrowser(t, address)
}

// What docs/operations/first-computer.md says of a click and of the keys is done to a real computer: the
// right button opens the desktop's menu, an arrow key moves in it and Escape closes it. The menu is
// opened once more, and its picture kept in SCREEN_PICTURE for the computer that woke again.
func TestAPersonClicksAndTypesInTheComputer(t *testing.T) {
	b := computer(t)
	empty := b.shown("anything", func(picture) bool { return true })
	opened := func() picture {
		b.rightClick(400, 300)
		return b.shown("a menu after the click", func(p picture) bool { return p.differs(empty) > apart })
	}
	menu := opened()
	b.typed("ArrowDown")
	b.shown("another line of the menu after ArrowDown", func(p picture) bool { return p.differs(menu) > apart && p.differs(empty) > apart })
	b.typed("Escape")
	b.shown("the empty desktop after Escape", func(p picture) bool { return p.differs(empty) < alike })

	kept, err := json.Marshal(opened())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("SCREEN_PICTURE"), kept, 0o600))
}

func TestThePersonsPictureIsStillThere(t *testing.T) {
	kept, err := os.ReadFile(os.Getenv("SCREEN_PICTURE"))
	require.NoError(t, err)
	var before picture
	require.NoError(t, json.Unmarshal(kept, &before))
	computer(t).shown("the picture from before the sleep", func(p picture) bool { return p.differs(before) < alike })
}
