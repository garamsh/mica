//go:build computer_real

package screen_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// picture is the screen as the page shows it, across by down cells of grey: small enough to compare, and
// coarse enough that two encodings of one screen are the same picture.
type picture []int

const across, down = 320, 200

var look = fmt.Sprintf(`((across, down) => {
	const small = new OffscreenCanvas(across, down).getContext("2d");
	small.drawImage(canvas, 0, 0, across, down);
	const c = small.getImageData(0, 0, across, down).data;
	return Array.from({ length: across * down }, (_, i) => Math.round((c[4 * i] + c[4 * i + 1] + c[4 * i + 2]) / 3));
})(%d, %d)`, across, down)

// String draws the picture in letters, so that a log shows what the screen did.
func (p picture) String() string {
	const shades = " .:-=+*#%@"
	var out strings.Builder
	for y := 0; y < down; y += 4 {
		for x := 0; x < across; x += 2 {
			out.WriteByte(shades[p[y*across+x]*(len(shades)-1)/255])
		}
		out.WriteByte('\n')
	}
	return out.String()
}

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

// A line of Openbox's menu, some 130 by 18 dots of 1280 by 800, is more cells than apart, and the noise of
// an encoding fewer than alike.
const apart, alike = 80, 20

// shown waits until the page shows a picture that fits and stays, since a menu may be seen half drawn.
func (b *browser) shown(what string, fits func(picture) bool) picture {
	b.t.Helper()
	b.until("show the computer's screen", func() (is bool) { b.eval("canvas.width > 0", &is); return is })
	now, same := make(picture, across*down), 0
	defer func() {
		if b.t.Failed() {
			b.t.Logf("the screen, where %s was waited for:\n%s", what, now)
		}
	}()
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
