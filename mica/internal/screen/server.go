package screen

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	keyboardv1alpha1 "github.com/garamsh/mica/lib/computerapi/keyboard/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	pointerv1alpha1 "github.com/garamsh/mica/lib/computerapi/pointer/v1alpha1"
)

//go:embed page.html
var page []byte

// sendTime is how long the page may take to read a picture.
const sendTime = 10 * time.Second

// Server serves the page of one computer's screen, below a path nobody can guess, since whoever opens the
// page has the computer. Each page that is open has a session of its own.
type Server struct {
	opts Options
	path string
	host string
}

// NewServer answers the server of the page and its URL on the listener's address.
func NewServer(lis net.Listener, opts Options) (*Server, string) {
	s := &Server{opts: opts, path: "/" + rand.Text() + "/", host: lis.Addr().String()}
	return s, "http://" + s.host + s.path
}

// ServeHTTP implements http.Handler. A name that is not this address is another site's, whose page got a
// browser to ask here.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Host != s.host || r.Method != http.MethodGet:
		http.Error(w, "not here", http.StatusForbidden)
	case r.URL.Path == s.path:
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
		_, _ = w.Write(page)
	case r.URL.Path == s.path+"session":
		// It refuses the page of another origin.
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(maxInput)
		p := &viewer{ws: ws}
		err = p.serve(r.Context(), s.opts)
		_ = ws.Close(websocket.StatusNormalClosure, short(err))
	default:
		http.NotFound(w, r)
	}
}

// short cuts what goes into the last message of a WebSocket.
func short(err error) string {
	text := err.Error()
	return strings.ToValidUTF8(text[:min(len(text), 120)], "")
}

const (
	// maxInput is the most bytes of an input, which a pasted text has the most of.
	maxInput = 1 << 20
	// typedAtOnce is how much of a text one action enters.
	typedAtOnce = 1024
)

// viewer is one page that is open.
type viewer struct {
	ws *websocket.Conn
	s  *session
}

// input is what the page says a person did. seen is the observation of the picture they saw.
type input struct {
	Do     string `json:"do"`
	X      uint32 `json:"x"`
	Y      uint32 `json:"y"`
	Seen   uint64 `json:"seen"`
	Button uint32 `json:"button"`
	Right  int32  `json:"right"`
	Up     int32  `json:"up"`
	Code   uint32 `json:"code"`
	Text   string `json:"text"`
}

// serve answers why the session is over, which the page is still to be told.
func (v *viewer) serve(ctx context.Context, opts Options) error {
	s, err := open(ctx, opts, func(note string) { v.note(ctx, note) })
	if err != nil {
		return err
	}
	v.s = s
	go s.frames(func(observation uint64, f *monitorv1alpha1.Frame) error { return v.show(ctx, observation, f) })
	go func() { s.close(v.take(ctx)) }()
	<-s.over
	return s.err
}

func (v *viewer) note(ctx context.Context, text string) {
	b, _ := json.Marshal(map[string]string{"note": text})
	ctx, cancel := context.WithTimeout(ctx, sendTime)
	defer cancel()
	_ = v.ws.Write(ctx, websocket.MessageText, b) // Its end is seen by who reads.
}

// show sends the page a picture: whether it is read alone, its observation, its width and its height, and
// then its bytes.
func (v *viewer) show(ctx context.Context, observation uint64, f *monitorv1alpha1.Frame) error {
	b := make([]byte, 0, 17+len(f.GetData()))
	whole := byte(0)
	if f.GetWhole() {
		whole = 1
	}
	b = append(b, whole)
	b = binary.BigEndian.AppendUint64(b, observation)
	b = binary.BigEndian.AppendUint32(b, f.GetSize().GetWidth())
	b = binary.BigEndian.AppendUint32(b, f.GetSize().GetHeight())
	ctx, cancel := context.WithTimeout(ctx, sendTime)
	defer cancel()
	return v.ws.Write(ctx, websocket.MessageBinary, append(b, f.GetData()...))
}

// take passes on what the page says until it closes.
func (v *viewer) take(ctx context.Context) error {
	inputs := make(chan input, 256)
	read := make(chan error, 1)
	go func() {
		defer close(inputs)
		for {
			_, b, err := v.ws.Read(ctx)
			if err != nil {
				read <- fmt.Errorf("the page is closed: %w", err)
				return
			}
			var i input
			if err := json.Unmarshal(b, &i); err != nil {
				read <- fmt.Errorf("the page sent %w", err)
				return
			}
			select {
			case inputs <- i:
			case <-v.s.over:
				read <- v.s.err
				return
			}
		}
	}()
	// Fewer than a computer lets wait.
	places := make(chan struct{}, 8)
	var ahead *input
	for {
		var i input
		if ahead != nil {
			i, ahead = *ahead, nil
		} else {
			next, more := <-inputs
			if !more {
				return <-read
			}
			i = next
		}
		select {
		case places <- struct{}{}:
		case <-v.s.over:
			return v.s.err
		}
		i, ahead = newest(i, inputs, ahead)
		if err := v.do(ctx, i, func() { <-places }); err != nil {
			return err
		}
	}
}

// newest answers the last of the moves that wait in a row, since each makes the one before it useless,
// and what was read after them.
func newest(i input, inputs <-chan input, ahead *input) (input, *input) {
	for i.Do == "move" && ahead == nil && len(inputs) > 0 {
		if next := <-inputs; next.Do == "move" {
			i = next
		} else {
			ahead = &next
		}
	}
	return i, ahead
}

// do has one input done, and ended called once it was.
func (v *viewer) do(ctx context.Context, i input, ended func()) error {
	a := &computerv1alpha1.Act{Observation: i.Seen}
	pointer := func(p *pointerv1alpha1.Action) { a.Action = &computerv1alpha1.Act_Pointer{Pointer: p} }
	keyboard := func(k *keyboardv1alpha1.Action) { a.Action = &computerv1alpha1.Act_Keyboard{Keyboard: k} }
	at := &pointerv1alpha1.Position{X: i.X, Y: i.Y}
	switch i.Do {
	case "move":
		pointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Move{Move: &pointerv1alpha1.Move{To: at}}})
	case "press":
		pointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Press{Press: &pointerv1alpha1.Press{Button: i.Button}}})
	case "release":
		pointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Release{Release: &pointerv1alpha1.Release{Button: i.Button}}})
	case "scroll":
		pointer(&pointerv1alpha1.Action{Action: &pointerv1alpha1.Action_Scroll{Scroll: &pointerv1alpha1.Scroll{At: at, Horizontal: i.Right, Vertical: i.Up}}})
	case "down":
		keyboard(&keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Press{Press: &keyboardv1alpha1.Press{Key: &keyboardv1alpha1.Key{Code: i.Code, Text: i.Text}}}})
	case "up":
		keyboard(&keyboardv1alpha1.Action{Action: &keyboardv1alpha1.Action_Release{Release: &keyboardv1alpha1.Release{Code: i.Code}}})
	case "type":
		return v.enter(ctx, i.Text, ended)
	default:
		return errors.New("the page asked for something this program does not know")
	}
	return v.s.act(a, v.ended(ctx, ended))
}

// ended tells the page why an input was not done.
func (v *viewer) ended(ctx context.Context, then func()) func(bool, string) {
	return func(done bool, why string) {
		if !done && why != "" {
			v.note(ctx, why)
		}
		then()
	}
}

// enter types a text, a piece after another.
func (v *viewer) enter(ctx context.Context, text string, ended func()) error {
	for {
		n := len(text)
		if n > typedAtOnce {
			n = typedAtOnce
			for text[n]&0xc0 == 0x80 { // Not within a letter.
				n--
			}
		}
		a := &computerv1alpha1.Act{Action: &computerv1alpha1.Act_Keyboard{Keyboard: &keyboardv1alpha1.Action{
			Action: &keyboardv1alpha1.Action_Type{Type: &keyboardv1alpha1.Type{Text: text[:n]}},
		}}}
		if text = text[n:]; text == "" {
			return v.s.act(a, v.ended(ctx, ended))
		}
		done := make(chan struct{})
		if err := v.s.act(a, v.ended(ctx, func() { close(done) })); err != nil {
			return err
		}
		select {
		case <-done:
		case <-v.s.over:
			return v.s.err
		}
	}
}
