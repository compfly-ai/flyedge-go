package flyedge

import (
	"context"
	"time"
)

type invocationResult struct {
	snapshot map[string]any
	id       string
	err      error
	out      *invocationOutput
	usage    *invocationUsageEnvelope
}
type invocationWork struct {
	cancel  context.CancelFunc
	session string
	usage   *invocationUsage
	out     *invocationOutput
}

// A v2 session owns work beyond a socket's lifetime; only transport is replaced.
type invocationSession struct {
	ctx            context.Context
	cancel         context.CancelFunc
	results        chan invocationResult
	active         map[string]invocationWork
	sessions       map[string]bool
	seen           map[string]time.Time
	unacknowledged map[string]invocationFrame
}

func newInvocationSession(ctx context.Context, capacity int) *invocationSession {
	ctx, cancel := context.WithCancel(ctx)
	return &invocationSession{ctx: ctx, cancel: cancel, results: make(chan invocationResult, capacity),
		active: map[string]invocationWork{}, sessions: map[string]bool{}, seen: map[string]time.Time{},
		unacknowledged: map[string]invocationFrame{}}
}
func (s *invocationSession) close() {
	s.cancel()
	for _, work := range s.active {
		work.cancel()
		work.usage.abandon()
		work.out.mu.Lock()
		work.out.closed = true
		work.out.mu.Unlock()
	}
}
