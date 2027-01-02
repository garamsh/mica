package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
)

func TestAHaltOfTheComputerEndsTheCallsOfAgents(t *testing.T) {
	run(t, func(t *testing.T, c *Computer, p *policy) {
		var mu sync.Mutex
		stopped := map[string]bool{}
		begin := func(name string, who Principal) (func(), error) {
			return c.BeginCall(t.Context(), who, func() {
				mu.Lock()
				defer mu.Unlock()
				stopped[name] = true
			})
		}
		for name, who := range map[string]Principal{"agent": anAgent, "person": aPerson, "refused": {Name: "tool"}} {
			_, err := begin(name, who)
			require.NoError(t, err)
		}
		over, err := begin("over", anAgent)
		require.NoError(t, err)
		over()

		agent := open(t, c, anAgent)
		// The policy takes its time to say whether a caller with no actor is a person.
		p.set(func(ctx context.Context, _ Principal, a Ask) (Decision, bool) {
			if a.Role == rolePerson {
				time.Sleep(haltAskTimeout / 2)
			}
			return Refuse, false
		})
		agent.must(halt(computerScope, roleAgent))
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, map[string]bool{"agent": true, "refused": true}, stopped)

		_, err = begin("late", anAgent)
		assert.ErrorIs(t, err, ErrHalted)
		_, err = begin("late", aPerson)
		assert.NoError(t, err)
		p.set(func(_ context.Context, _ Principal, a Ask) (Decision, bool) {
			return Unavailable, a.Action == computerapi.ActionRoleAssume && a.Role == rolePerson
		})
		_, err = begin("late", aPerson)
		assert.ErrorIs(t, err, ErrHalted, "with no decision it counts as an agent's")
		assert.Len(t, c.calls, 4, "those that were refused are not counted")

		agent.must(resume(computerScope, roleAgent))
		_, err = begin("again", anAgent)
		assert.NoError(t, err)
	})
}
