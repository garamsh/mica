package egressapi

import "time"

// LLMUsage is one workspace's use of one LLM secret for one model in one minute (UTC), as the
// gateway counts it from the answers' usage: the requests it carried, the tokens of the requests
// and of the answers, and the requests it refused for the model or a limit (ADR 0111). It holds no
// prompt, answer, key or placeholder. It is the count ADR 0104 item 10's records take (#1031).
type LLMUsage struct {
	Workspace    string    `json:"workspace"`
	Secret       SecretRef `json:"secret"`
	Model        string    `json:"model"`
	Minute       time.Time `json:"minute"`
	Requests     int64     `json:"requests"`
	InputTokens  int64     `json:"inputTokens"`
	OutputTokens int64     `json:"outputTokens"`
	Refused      int64     `json:"refused"`
}

// The limits an LLMLimit names.
const (
	LimitRequestsPerMinute = "requestsPerMinute"
	LimitTokensPerDay      = "tokensPerDay"
)

// LLMLimit is a request a workspace sent through an LLM secret past one of its limits, which the
// gateway refused with 429 at At, until RetryAfter.
type LLMLimit struct {
	Workspace  string    `json:"workspace"`
	Secret     SecretRef `json:"secret"`
	Model      string    `json:"model"`
	Limit      string    `json:"limit"`
	At         time.Time `json:"at"`
	RetryAfter time.Time `json:"retryAfter"`
}
