package gateway

// Mock is the test and dev gateway: it records calls and replays canned outcomes.
// Moved out of gateway.go unchanged.

import (
	"context"
	"sync"
)

// Mock records calls and replays canned outcomes. Safe for concurrent workers.
type Mock struct {
	mu    sync.Mutex
	calls []Request
	// FailURLs makes any call to a matching URL fail (error-path tests).
	FailURLs map[string]error
}

func NewMock() *Mock { return &Mock{FailURLs: map[string]error{}} }

func (m *Mock) Call(_ context.Context, req Request) (Response, error) {
	m.mu.Lock()
	m.calls = append(m.calls, req)
	m.mu.Unlock()

	if err, bad := m.FailURLs[req.URL]; bad {
		return Response{StatusCode: 502}, err
	}
	return Response{StatusCode: 200, Body: `{"status":"ok"}`}, nil
}

// Calls returns a copy of everything recorded so far.
func (m *Mock) Calls() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Request, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *Mock) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}
