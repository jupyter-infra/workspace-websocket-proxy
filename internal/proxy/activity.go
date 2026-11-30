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
// idle detection.
type activityTracker struct {
	now  func() time.Time
	open atomic.Int32
	// lastClosed is when the most recent session ended, in Unix nanoseconds. It
	// starts at the proxy's start time; a zero value would read as idle since 1970
	// and stop the workspace at the next check.
	lastClosed atomic.Int64
}

func newActivityTracker(now func() time.Time) *activityTracker {
	t := &activityTracker{now: now}
	t.lastClosed.Store(now().UnixNano())
	return t
}

func (t *activityTracker) begin() {
	t.open.Add(1)
}

// end stores the time before dropping the count, so a reader never sees zero
// sessions with a stale timestamp.
func (t *activityTracker) end() {
	t.lastClosed.Store(t.now().UnixNano())
	t.open.Add(-1)
}

// lastActive is now while any session is open, otherwise when the last one closed.
func (t *activityTracker) lastActive() time.Time {
	if t.open.Load() > 0 {
		return t.now()
	}
	return time.Unix(0, t.lastClosed.Load())
}
