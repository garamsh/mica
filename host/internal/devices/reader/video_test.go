package reader_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/devices/readerapi"
)

func TestReader_WritesTheScreenInH264WhileItIsAsked(t *testing.T) {
	each(t, func(t *testing.T, n *node) {
		fake := n.up(monitor)
		n.watchMonitor()
		first, _ := next[*readerapi.FromReader_Event](n)
		n.say(&readerapi.Encode{On: true})
		e, _ := next[*readerapi.FromReader_Encoded](n)
		assert.True(t, e.Encoded.GetWhole())
		assert.NotZero(t, e.Encoded.GetSequence())
		assert.NotNil(t, first)
		n.say(&readerapi.Encode{On: true, Again: true})
		again, _ := next[*readerapi.FromReader_Encoded](n)
		assert.False(t, again.Encoded.GetWhole(), "it follows on the first")
		assert.Equal(t, e.Encoded.GetSequence(), again.Encoded.GetSequence())
		n.say(&readerapi.Encode{})

		// What is sent after the answer to a stop is of after the video was off.
		n.say(&readerapi.Neutral{Device: monitor, Number: 1})
		next[*readerapi.FromReader_IsNeutral](n)
		time.Sleep(50 * time.Millisecond)
		fake.Change()
		next[*readerapi.FromReader_Event](n)
		time.Sleep(50 * time.Millisecond)
		n.say(&readerapi.Neutral{Device: monitor, Number: 2})
		for told := false; !told; {
			g, open := <-n.got
			require.True(t, open)
			require.Nil(t, g.m.GetEncoded())
			told = g.m.GetIsNeutral() != nil
		}
	})
}
