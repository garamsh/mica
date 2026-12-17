package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/garamsh/mvmd/lib/nodeapi"
)

// NodeAPI is a client of the node API's wake, pause and exec (lib/nodeapi). It authenticates as
// the node API does (ADR 0125): by the TLS client certificate its http.Client carries, by the
// bearer token it was given, or both.
type NodeAPI struct {
	client *http.Client
	token  string
}

// NewNodeAPI returns a node API client that calls through client and, when token is not empty,
// sends it as a bearer token, such as a ServiceAccount token of audience mvmd-node-api.
func NewNodeAPI(client *http.Client, token string) *NodeAPI {
	return &NodeAPI{client: client, token: token}
}

// Wake wakes the Sandbox's VM at the node API endpoint and answers its state after the call.
func (c *NodeAPI) Wake(ctx context.Context, endpoint string, sandbox nodeapi.Sandbox) (nodeapi.State, error) {
	return c.state(ctx, endpoint, nodeapi.CallWake, sandbox)
}

// Pause pauses the Sandbox's VM in memory at the node API endpoint and answers its state after the
// call.
func (c *NodeAPI) Pause(ctx context.Context, endpoint string, sandbox nodeapi.Sandbox) (nodeapi.State, error) {
	return c.state(ctx, endpoint, nodeapi.CallPause, sandbox)
}

func (c *NodeAPI) state(ctx context.Context, endpoint string, call nodeapi.Call, sandbox nodeapi.Sandbox) (nodeapi.State, error) {
	resp, err := c.do(ctx, endpoint, call, sandbox, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var answer nodeapi.StateResponse
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return "", fmt.Errorf("%s: the answer: %w", call.Action, err)
	}
	return answer.State, nil
}

// Exec runs req in the Sandbox's VM at the node API endpoint, reads its output to the end and
// answers how it ended. A command that did not run to its end, or an answer that ends without
// its exit line, is an error.
func (c *NodeAPI) Exec(ctx context.Context, endpoint string, sandbox nodeapi.Sandbox, req nodeapi.ExecRequest) (nodeapi.ExecExit, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nodeapi.ExecExit{}, err
	}
	resp, err := c.do(ctx, endpoint, nodeapi.CallExec, sandbox, body)
	if err != nil {
		return nodeapi.ExecExit{}, err
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 64<<10), 16<<20)
	for lines.Scan() {
		var event nodeapi.ExecEvent
		if err := json.Unmarshal(lines.Bytes(), &event); err != nil {
			return nodeapi.ExecExit{}, fmt.Errorf("exec: an answer line: %w", err)
		}
		if event.Exit == nil {
			continue
		}
		if event.Exit.Reason != "" {
			return *event.Exit, fmt.Errorf("exec: the command did not run to its end: %s", event.Exit.Reason)
		}
		return *event.Exit, nil
	}
	if err := lines.Err(); err != nil {
		return nodeapi.ExecExit{}, fmt.Errorf("exec: the answer: %w", err)
	}
	return nodeapi.ExecExit{}, errors.New("exec: the answer ended without its exit")
}

// do makes call on the Sandbox at endpoint with body, a JSON document or nil, and answers the
// response of a call that succeeded; a call answered with an error status is an error of its
// problem document.
func (c *NodeAPI) do(ctx context.Context, endpoint string, call nodeapi.Call, sandbox nodeapi.Sandbox, body []byte) (*http.Response, error) {
	path := strings.NewReplacer("{namespace}", sandbox.Namespace, "{name}", sandbox.Name).Replace(call.Pattern)
	req, err := http.NewRequestWithContext(ctx, call.Method, strings.TrimSuffix(endpoint, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var problem nodeapi.Problem
	if json.Unmarshal(data, &problem) == nil && problem.Type != "" {
		return nil, &ProblemError{Action: call.Action, Problem: problem}
	}
	return nil, fmt.Errorf("%s: HTTP %d: %s", call.Action, resp.StatusCode, bytes.TrimSpace(data))
}

// ProblemError is a node API call answered with a problem document.
type ProblemError struct {
	Action  nodeapi.Action
	Problem nodeapi.Problem
}

func (e *ProblemError) Error() string {
	msg := fmt.Sprintf("%s: %d %s", e.Action, e.Problem.Status, e.Problem.Title)
	if e.Problem.Detail != "" {
		msg += ": " + e.Problem.Detail
	}
	return msg
}
