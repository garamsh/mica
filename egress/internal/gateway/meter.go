package gateway

import (
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/egressapi"
)

// meter holds, in memory, each workspace's use of each LLM secret: the window its limits are
// counted in, and the per-minute counts of each model that have not been taken yet. A restart of
// the gateway starts both again (ADR 0111).
type meter struct {
	mu      sync.Mutex
	windows map[use]*window
	minutes map[minuteKey]*egressapi.LLMUsage
}

// use is one workspace's use of one secret.
type use struct {
	workspace string
	secret    egressapi.SecretRef
}

// window is the minute and the day (UTC) a use's limits are counted in, and what each holds.
type window struct {
	minute   time.Time
	requests int64
	day      time.Time
	tokens   int64
}

type minuteKey struct {
	use
	model  string
	minute time.Time
}

func newMeter() *meter {
	return &meter{windows: map[use]*window{}, minutes: map[minuteKey]*egressapi.LLMUsage{}}
}

// windowOf returns u's window, moved on to now's minute and day.
func (m *meter) windowOf(u use, now time.Time) *window {
	w := m.windows[u]
	if w == nil {
		w = &window{}
		m.windows[u] = w
	}
	if minute := now.Truncate(time.Minute); !w.minute.Equal(minute) {
		w.minute, w.requests = minute, 0
	}
	if day := now.Truncate(24 * time.Hour); !w.day.Equal(day) {
		w.day, w.tokens = day, 0
	}
	return w
}

// admit counts a request of u at now against limits and returns "", or, for a request past one,
// the limit it is past and when the window that holds it ends; such a request is counted refused.
// A request is admitted while the day's tokens are below the limit, so the request that crosses
// it is carried and the next refused. Tokens are counted only when an answer ends, so every request
// admitted below the limit, concurrent ones included, is carried and can pass it by its own tokens.
func (m *meter) admit(u use, model string, limits egressapi.LLMLimits, now time.Time) (string, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.windowOf(u, now)
	switch {
	case limits.RequestsPerMinute > 0 && w.requests >= limits.RequestsPerMinute:
		m.usage(u, model, now).Refused++
		return egressapi.LimitRequestsPerMinute, w.minute.Add(time.Minute)
	case limits.TokensPerDay > 0 && w.tokens >= limits.TokensPerDay:
		m.usage(u, model, now).Refused++
		return egressapi.LimitTokensPerDay, w.day.Add(24 * time.Hour)
	}
	w.requests++
	return "", time.Time{}
}

// refuse counts a request of u for model at now that the gateway refused for its model.
func (m *meter) refuse(u use, model string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage(u, model, now).Refused++
}

// count adds a carried request of u for model at now, and the tokens its answer's usage counts.
func (m *meter) count(u use, model string, now time.Time, in, out int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.windowOf(u, now).tokens += in + out
	c := m.usage(u, model, now)
	c.Requests++
	c.InputTokens += in
	c.OutputTokens += out
}

func (m *meter) usage(u use, model string, now time.Time) *egressapi.LLMUsage {
	k := minuteKey{u, model, now.Truncate(time.Minute)}
	c := m.minutes[k]
	if c == nil {
		c = &egressapi.LLMUsage{Workspace: u.workspace, Secret: u.secret, Model: model, Minute: k.minute}
		m.minutes[k] = c
	}
	return c
}

// take returns, and forgets, the counts of every minute that ended by now, ordered by minute,
// workspace, secret and model, and forgets the windows of days that ended.
func (m *meter) take(now time.Time) []egressapi.LLMUsage {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := now.Truncate(time.Minute)
	var out []egressapi.LLMUsage
	for k, c := range m.minutes {
		if k.minute.Before(current) {
			out = append(out, *c)
			delete(m.minutes, k)
		}
	}
	day := now.Truncate(24 * time.Hour)
	for u, w := range m.windows {
		if w.day.Before(day) {
			delete(m.windows, u)
		}
	}
	slices.SortFunc(out, func(a, b egressapi.LLMUsage) int {
		if c := a.Minute.Compare(b.Minute); c != 0 {
			return c
		}
		for _, c := range [][2]string{{a.Workspace, b.Workspace}, {a.Secret.String(), b.Secret.String()}, {a.Model, b.Model}} {
			if c[0] != c[1] {
				if c[0] < c[1] {
					return -1
				}
				return 1
			}
		}
		return 0
	})
	return out
}
