/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package proxy

import (
	"sync/atomic"
	"time"
)

// activityTracker records when a client was last connected, for the operator's
// idle detection. It counts established sessions only, so a request that fails
// the WebSocket upgrade does not count as activity.
type activityTracker struct {
	open atomic.Int32
	// lastClosed is when the most recent session ended, in Unix nanoseconds. It
	// starts at the proxy's start time so a restarted sidecar neither stops the
	// workspace at the next check nor extends the clock beyond its own restart.
	lastClosed atomic.Int64
}

func newActivityTracker(now time.Time) *activityTracker {
	t := &activityTracker{}
	t.lastClosed.Store(now.UnixNano())
	return t
}

// begin records an established session.
func (t *activityTracker) begin() {
	t.open.Add(1)
}

// end records a session closing. The time is stored before the count drops so a
// reader never sees zero sessions with a stale timestamp.
func (t *activityTracker) end() {
	t.lastClosed.Store(time.Now().UnixNano())
	t.open.Add(-1)
}

// lastActive is now while any session is open, otherwise when the last one closed.
func (t *activityTracker) lastActive() time.Time {
	if t.open.Load() > 0 {
		return time.Now()
	}
	return time.Unix(0, t.lastClosed.Load())
}
