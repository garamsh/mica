//go:build chrome_real || computer_real

package screen_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"
)

// browser is a page in a Chrome of the test's own, driven over its DevTools protocol. CHROME names the
// program, google-chrome without it.
type browser struct {
	t       *testing.T
	ws      *websocket.Conn
	session string
	calls   int
}

func openBrowser(t *testing.T, url string) *browser {
	t.Helper()
	program := os.Getenv("CHROME")
	if program == "" {
		program = "google-chrome"
	}
	// Of a browser with a person it would ask the desktop's keyring and the network for its own sake, and
	// wait for them.
	args := []string{
		"--headless", "--remote-debugging-port=0", "--user-data-dir=" + t.TempDir(), "--no-first-run", "--disable-gpu", "--window-size=700,500",
		"--password-store=basic", "--disable-background-networking", "--disable-component-update", "--disable-sync",
	}
	if os.Getuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, program, args...)
	said, err := cmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(cancel)
	late := time.AfterFunc(wait, cancel)
	at, before := "", ""
	for lines := bufio.NewScanner(said); at == "" && lines.Scan(); before += lines.Text() + "\n" {
		_, at, _ = strings.Cut(lines.Text(), "DevTools listening on ")
	}
	require.True(t, late.Stop() && at != "", "%s did not say where it listens within %v, but this:\n%s", program, wait, before)
	go func() { _, _ = io.Copy(io.Discard, said) }()

	b := &browser{t: t}
	b.ws, _, err = websocket.Dial(t.Context(), at, nil)
	require.NoError(t, err)
	b.ws.SetReadLimit(1 << 24)
	t.Cleanup(func() {
		// Killed, it would leave processes that still write to its folder.
		if err := wsjson.Write(ctx, b.ws, map[string]any{"id": 1 << 20, "method": "Browser.close"}); err != nil {
			t.Error(err)
		}
		late := time.AfterFunc(wait, cancel)
		defer late.Stop()
		_ = cmd.Wait()
		_ = b.ws.CloseNow()
	})
	var page struct{ TargetID string }
	b.call("Target.createTarget", map[string]any{"url": url}, &page)
	var attached struct{ SessionID string }
	b.call("Target.attachToTarget", map[string]any{"targetId": page.TargetID, "flatten": true}, &attached)
	b.session = attached.SessionID
	b.until("open the page", func() (is bool) {
		b.eval(`location.href !== "about:blank" && document.readyState === "complete"`, &is)
		return is
	})
	return b
}

// until asks the page again and again, for one question at a time is asked of it.
func (b *browser) until(what string, is func() bool) {
	b.t.Helper()
	for late := time.Now().Add(wait); !is(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(late) {
			var said string
			b.eval(`document.querySelector("output")?.textContent ?? document.body.innerText`, &said)
			require.Fail(b.t, "the browser did not "+what, "the page says: %q", said)
		}
	}
}

func (b *browser) call(method string, params map[string]any, answer any) {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.t.Context(), wait)
	defer cancel()
	b.calls++
	ask := map[string]any{"id": b.calls, "method": method, "params": params}
	if b.session != "" {
		ask["sessionId"] = b.session
	}
	require.NoError(b.t, wsjson.Write(ctx, b.ws, ask))
	for {
		var got struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		require.NoError(b.t, wsjson.Read(ctx, b.ws, &got), method)
		if got.ID != b.calls {
			continue
		}
		require.Nil(b.t, got.Error, method)
		if answer != nil {
			require.NoError(b.t, json.Unmarshal(got.Result, answer))
		}
		return
	}
}

// eval answers what the page's script says of an expression.
func (b *browser) eval(expression string, answer any) {
	b.t.Helper()
	var got struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	b.call("Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true}, &got)
	require.Empty(b.t, string(got.ExceptionDetails), expression)
	if answer != nil {
		require.NoError(b.t, json.Unmarshal(got.Result.Value, answer), expression)
	}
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

// mouse does something with the mouse at a place of the computer's screen.
func (b *browser) mouse(kind string, x, y int, more map[string]any) {
	b.t.Helper()
	var at [2]float64
	b.eval(fmt.Sprintf("(() => { const r = canvas.getBoundingClientRect(); return [r.left + (%d + .5) * r.width / canvas.width, r.top + (%d + .5) * r.height / canvas.height]; })()", x, y), &at)
	params := map[string]any{"type": kind, "x": at[0], "y": at[1]}
	maps.Copy(params, more)
	b.call("Input.dispatchMouseEvent", params, nil)
}

func (b *browser) key(kind, code, key string) {
	b.t.Helper()
	b.call("Input.dispatchKeyEvent", map[string]any{"type": kind, "code": code, "key": key, "text": map[bool]string{true: key}[kind == "keyDown"]}, nil)
}
