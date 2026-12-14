package gateway

import (
	"bytes"
	"encoding/json"
)

// maxUsageScan bounds what the gateway keeps of an answer to read its usage from: the whole of an
// answer that is not a stream, and one line of a stream. An answer or a line past it is carried
// whole, and counts no tokens from what was past the bound.
const maxUsageScan = 4 << 20

// usageScan reads the tokens an answer's usage counts, as the answer is carried: the input
// tokens, its cache's among them, and the output tokens. An Anthropic-shaped answer counts them in
// usage, or in a stream's message_start in message.usage and its message_delta in usage, the
// output there counted so far; an OpenAI-shaped one in usage, and a stream's last chunk where the
// request asked for it. Each count is the largest any part of the answer gives.
type usageScan struct {
	stream bool
	buf    []byte
	over   bool
	in     int64
	out    int64
}

// Write takes the next bytes of the answer.
func (s *usageScan) Write(p []byte) (int, error) {
	n := len(p)
	if !s.stream {
		s.keep(p)
		return len(p), nil
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.keep(p)
			break
		}
		s.keep(p[:i])
		if !s.over {
			s.line(s.buf)
		}
		s.buf, s.over = s.buf[:0], false
		p = p[i+1:]
	}
	return n, nil
}

func (s *usageScan) keep(p []byte) {
	if s.over || len(s.buf)+len(p) > maxUsageScan {
		s.over = true
		return
	}
	s.buf = append(s.buf, p...)
}

// line reads one line of a stream: a data line's JSON.
func (s *usageScan) line(l []byte) {
	if data, ok := bytes.CutPrefix(bytes.TrimSuffix(l, []byte("\r")), []byte("data:")); ok {
		s.read(bytes.TrimSpace(data))
	}
}

// end reads the answer that is not a stream, once it is whole.
func (s *usageScan) end() {
	if !s.stream && !s.over {
		s.read(s.buf)
	}
}

type usageFields struct {
	InputTokens         int64 `json:"input_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
}

// usageHolder is a JSON object that may hold a usage.
type usageHolder struct {
	Usage *usageFields `json:"usage"`
}

func (s *usageScan) read(js []byte) {
	var v struct {
		usageHolder
		Message usageHolder `json:"message"`
	}
	if json.Unmarshal(js, &v) != nil {
		return
	}
	for _, u := range []*usageFields{v.Usage, v.Message.Usage} {
		if u == nil {
			continue
		}
		s.in = max(s.in, u.InputTokens+u.CacheCreationTokens+u.CacheReadTokens+u.PromptTokens)
		s.out = max(s.out, u.OutputTokens+u.CompletionTokens)
	}
}
