// Package screen shows a computer's screen on a page of this machine and passes on what a person does
// there: a client of the Computer contract (docs/architecture/computer.md), and the page's server.
package screen

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

const (
	// leaseTime is how long a lease goes on when this program ends without a word, and renewEvery how often
	// it is renewed.
	leaseTime  = 10 * time.Second
	renewEvery = 3 * time.Second
	// answerTime is the longest a computer takes to answer, which may have to wake for a lease.
	answerTime = 90 * time.Second
	// validFor is how long an input may wait to be done. One that is later than this surprises a person.
	validFor = 5 * time.Second
)

// Options say which computer, and as whom.
type Options struct {
	Endpoint wire.Endpoint
	// Token answers the caller's bearer token now, empty where the certificate of Endpoint speaks for it.
	Token func() (string, error)
	Role  computerv1alpha1.Role
	// Still is how long after a person's last input the agents may act again.
	Still time.Duration
}

// refusedError is a computer's refusal.
type refusedError struct{ *computerv1alpha1.Refusal }

func (e refusedError) Error() string {
	return fmt.Sprintf("the computer refused it: %s %s", e.GetReason(), e.GetDetail())
}

// session is one with a computer whose screen it watches.
type session struct {
	opts           Options
	control, media *wire.Conn
	// began is when the computer's clock read now.
	began time.Time
	now   uint64
	// controls are the leases that control a device, by its capability.
	controls map[string]string

	mu      sync.Mutex
	last    uint64
	acts    uint64
	epoch   uint64
	answers map[uint64]chan *computerv1alpha1.Answer
	ends    map[string]func(*computerv1alpha1.ActionEnd)

	once sync.Once
	over chan struct{}
	err  error
}

// open begins a session and watches the screen. What the caller may not control, or another does, it is
// left without; notes says so.
func open(ctx context.Context, opts Options, notes func(string)) (_ *session, err error) {
	header, err := opts.header()
	if err != nil {
		return nil, err
	}
	role := computerapi.RolePerson
	if opts.Role == computerv1alpha1.Role_ROLE_AGENT {
		role = computerapi.RoleAgent
	}
	control, err := opts.Endpoint.Dial(ctx, computerapi.PathControl+"?role="+role, header, wire.MaxControl)
	if err != nil {
		return nil, fmt.Errorf("open a session: %w", err)
	}
	s := &session{
		opts: opts, control: control, began: time.Now(), controls: map[string]string{},
		answers: map[uint64]chan *computerv1alpha1.Answer{}, ends: map[string]func(*computerv1alpha1.ActionEnd){}, over: make(chan struct{}),
	}
	defer func() {
		if err != nil {
			s.close(err)
		}
	}()
	first := &computerv1alpha1.ControlMessage{}
	if _, err := control.Receive(first); err != nil {
		return nil, fmt.Errorf("open a session: %w", err)
	}
	welcome := first.GetWelcome()
	if welcome == nil {
		return nil, errors.New("the computer began with something else than its welcome")
	}
	s.epoch, s.now = welcome.GetEpoch(), welcome.GetNowNs()
	if s.media, err = opts.Endpoint.Dial(ctx, computerapi.PathMedia, header, wire.MaxMedia); err != nil {
		return nil, fmt.Errorf("open the session's media connection: %w", err)
	}
	err = s.media.Send(&computerv1alpha1.MediaRequest{Id: 1, Request: &computerv1alpha1.MediaRequest_OpenMedia{
		OpenMedia: &computerv1alpha1.OpenMedia{Session: welcome.GetSession(), MediaToken: welcome.GetMediaToken()},
	}})
	if err != nil {
		return nil, fmt.Errorf("open the session's media connection: %w", err)
	}
	go s.listen(notes)
	go s.renew(ctx)

	watch := &computerv1alpha1.Acquire{Capability: computerapi.CapabilityMonitor, Role: opts.Role, Mode: computerv1alpha1.Mode_MODE_WATCH, Ttl: durationpb.New(leaseTime), Watch: &computerv1alpha1.Acquire_Monitor{
		Monitor: &monitorv1alpha1.Watch{Formats: []monitorv1alpha1.Format{monitorv1alpha1.Format_FORMAT_H264}},
	}}
	if _, err := s.ask(ctx, &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: watch}}); err != nil {
		return nil, fmt.Errorf("watch the screen: %w", err)
	}
	for _, capability := range []string{computerapi.CapabilityPointer, computerapi.CapabilityKeyboard} {
		r := &computerv1alpha1.Acquire{Capability: capability, Role: opts.Role, Mode: computerv1alpha1.Mode_MODE_CONTROL, Ttl: durationpb.New(leaseTime)}
		if opts.Role == computerv1alpha1.Role_ROLE_PERSON {
			r.Still = durationpb.New(opts.Still)
		}
		a, err := s.ask(ctx, &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Acquire{Acquire: r}})
		var refused refusedError
		switch {
		case errors.As(err, &refused):
			notes(fmt.Sprintf("%s is not controlled from here: %s %s", capability, refused.GetReason(), refused.GetDetail()))
		case err != nil:
			return nil, err
		default:
			s.controls[capability] = a.GetAcquired().GetLease()
		}
	}
	return s, nil
}

func (o Options) header() (http.Header, error) {
	h := http.Header{}
	token, err := o.Token()
	if err != nil {
		return nil, err
	}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	return h, nil
}

// close ends the session, for the first reason it is given. The computer lets go of what it held down.
func (s *session) close(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.over)
		_ = s.control.Close()
		if s.media != nil {
			_ = s.media.Close()
		}
	})
}

// send sends a request, whose answer comes on the channel, which is nil for one that none waits for.
func (s *session) send(r *computerv1alpha1.ControlRequest, answer chan *computerv1alpha1.Answer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	r.Id = s.last
	if answer != nil {
		s.answers[r.Id] = answer
	}
	if err := s.control.Send(r); err != nil {
		return fmt.Errorf("ask the computer: %w", err)
	}
	return nil
}

func (s *session) ask(ctx context.Context, r *computerv1alpha1.ControlRequest) (*computerv1alpha1.Answer, error) {
	answer := make(chan *computerv1alpha1.Answer, 1)
	if err := s.send(r, answer); err != nil {
		return nil, err
	}
	late := time.NewTimer(answerTime)
	defer late.Stop()
	select {
	case a := <-answer:
		if r := a.GetRefusal(); r != nil {
			return nil, refusedError{r}
		}
		return a, nil
	case <-s.over:
		return nil, s.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-late.C:
		return nil, fmt.Errorf("the computer did not answer within %v", answerTime)
	}
}

// listen takes what the computer says on the control connection.
func (s *session) listen(notes func(string)) {
	for {
		m := &computerv1alpha1.ControlMessage{}
		if _, err := s.control.Receive(m); err != nil {
			s.close(fmt.Errorf("the session is over: %w", err))
			return
		}
		if a := m.GetAnswer(); a != nil {
			s.mu.Lock()
			answer := s.answers[a.GetId()]
			delete(s.answers, a.GetId())
			s.mu.Unlock()
			if answer != nil {
				answer <- a
			}
			continue
		}
		switch e := m.GetEvent().GetEvent().(type) {
		case *computerv1alpha1.ControlEvent_ActionEnd:
			s.mu.Lock()
			ended := s.ends[e.ActionEnd.GetKey()]
			delete(s.ends, e.ActionEnd.GetKey())
			s.mu.Unlock()
			if ended != nil {
				ended(e.ActionEnd)
			}
		case *computerv1alpha1.ControlEvent_EpochRaised:
			s.mu.Lock()
			s.epoch = e.EpochRaised.GetEpoch()
			s.mu.Unlock()
			notes("somebody halted the computer")
		case *computerv1alpha1.ControlEvent_LeaseLost:
			// The screen, the pointer and the keyboard go together: the page opens another session.
			s.close(fmt.Errorf("a lease was lost: %s", e.LeaseLost.GetReason()))
			return
		case *computerv1alpha1.ControlEvent_SessionEnded:
			s.close(fmt.Errorf("the computer ended the session: %s", e.SessionEnded.GetReason()))
			return
		}
	}
}

func (s *session) renew(ctx context.Context) {
	for {
		select {
		case <-time.After(renewEvery):
		case <-s.over:
			return
		}
		token, err := s.opts.Token()
		if err == nil {
			_, err = s.ask(ctx, &computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Renew{Renew: &computerv1alpha1.Renew{Token: token}}})
		}
		var refused refusedError
		if errors.As(err, &refused) && refused.GetReason() == computerv1alpha1.RefusalReason_REFUSAL_REASON_POLICY_UNAVAILABLE {
			continue // What the session has stays as long as it had it.
		}
		if err != nil {
			s.close(fmt.Errorf("renew the session: %w", err))
			return
		}
	}
}

// frames gives each picture to show until the session is over, whose reason it answers.
func (s *session) frames(show func(observation uint64, f *monitorv1alpha1.Frame) error) error {
	for {
		m := &computerv1alpha1.MediaMessage{}
		if _, err := s.media.Receive(m); err != nil {
			s.close(fmt.Errorf("the media connection is over: %w", err))
			return s.err
		}
		if r := m.GetMediaRefused(); r != nil {
			s.close(refusedError{r.GetRefusal()})
			return s.err
		}
		if f := m.GetEvent().GetFrame(); f != nil {
			if err := show(m.GetEvent().GetObservation(), f); err != nil {
				s.close(err)
				return err
			}
		}
	}
}

// act has a device do something, and ended be told how that ended. It answers nothing for a device that
// is not controlled from here.
func (s *session) act(a *computerv1alpha1.Act, ended func(done bool, why string)) error {
	capability := computerapi.CapabilityKeyboard
	if a.GetPointer() != nil {
		capability = computerapi.CapabilityPointer
	}
	a.Lease = s.controls[capability]
	if a.Lease == "" {
		ended(false, "")
		return nil
	}
	s.mu.Lock()
	s.acts++
	a.Key, a.Epoch = strconv.FormatUint(s.acts, 10), s.epoch
	a.ExpiresNs = s.now + uint64(time.Since(s.began)+validFor)
	s.ends[a.Key] = func(e *computerv1alpha1.ActionEnd) {
		ended(e.GetOutcome() == computerv1alpha1.Outcome_OUTCOME_DONE, e.GetOutcome().String()+" "+e.GetDetail())
	}
	s.mu.Unlock()
	answer := make(chan *computerv1alpha1.Answer, 1)
	if err := s.send(&computerv1alpha1.ControlRequest{Request: &computerv1alpha1.ControlRequest_Act{Act: a}}, answer); err != nil {
		return err
	}
	go func() {
		select {
		case got := <-answer:
			if r := got.GetRefusal(); r != nil {
				s.mu.Lock()
				delete(s.ends, a.Key)
				s.mu.Unlock()
				ended(false, r.GetReason().String()+" "+r.GetDetail())
			}
		case <-s.over:
		}
	}()
	return nil
}
