package agent

import (
	"sync"
	"time"
)

// DefaultCoalesceWindow matches Paseo's AGENT_STREAM_COALESCE_DEFAULT_WINDOW_MS (60ms).
const DefaultCoalesceWindow = 60 * time.Millisecond

// StreamCoalescer buffers rapid streaming event updates (assistant message
// chunks, thinking chunks, and in-progress tool updates) using a leading-edge +
// trailing-window strategy modeled after Paseo's AgentStreamCoalescer:
//
//   - The first event after an idle window flushes immediately (0ms latency).
//   - Subsequent updates within windowMs are collapsed by event ID (keeping the
//     latest snapshot) and flushed once the trailing timer fires.
//   - Terminal tool calls (completed/failed) and non-streaming events flush
//     immediately so state transitions are never delayed.
type StreamCoalescer struct {
	window  time.Duration
	onFlush func(Event)

	mu        sync.Mutex
	order     []string
	pending   map[string]Event
	timer     *time.Timer
	lastFlush time.Time
	closed    bool
}

// NewStreamCoalescer creates a coalescer that delivers collapsed events to onFlush.
func NewStreamCoalescer(window time.Duration, onFlush func(Event)) *StreamCoalescer {
	if window <= 0 {
		window = DefaultCoalesceWindow
	}
	return &StreamCoalescer{
		window:  window,
		onFlush: onFlush,
		pending: make(map[string]Event),
	}
}

func isCoalescableEvent(ev Event) bool {
	if ev.ID == "" {
		return false
	}
	switch ev.Kind {
	case EventMessage, EventThinking:
		return ev.Streaming
	case EventTool:
		return ev.ToolStatus == ToolRunning || ev.ToolStatus == ""
	default:
		return false
	}
}

// Push submits an event. Coalescable streaming updates are buffered; terminal
// or non-coalescable events flush any pending buffer first and emit immediately.
func (c *StreamCoalescer) Push(ev Event) {
	if c == nil {
		return
	}
	if !isCoalescableEvent(ev) {
		c.Flush()
		if c.onFlush != nil {
			c.onFlush(ev)
		}
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if _, exists := c.pending[ev.ID]; !exists {
		c.order = append(c.order, ev.ID)
	}
	c.pending[ev.ID] = ev

	if c.timer == nil {
		if c.lastFlush.IsZero() || time.Since(c.lastFlush) >= c.window {
			batch := c.drainLocked()
			c.mu.Unlock()
			c.deliver(batch)
			return
		}
		c.timer = time.AfterFunc(c.window, c.Flush)
	}
	c.mu.Unlock()
}

// Flush immediately delivers all buffered events in insertion order.
func (c *StreamCoalescer) Flush() {
	if c == nil {
		return
	}
	c.mu.Lock()
	batch := c.drainLocked()
	c.mu.Unlock()
	c.deliver(batch)
}

// Close flushes pending events and stops any scheduled timer.
func (c *StreamCoalescer) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	batch := c.drainLocked()
	c.mu.Unlock()
	c.deliver(batch)
}

func (c *StreamCoalescer) drainLocked() []Event {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if len(c.order) == 0 {
		return nil
	}
	batch := make([]Event, 0, len(c.order))
	for _, id := range c.order {
		if ev, ok := c.pending[id]; ok {
			batch = append(batch, ev)
		}
	}
	c.order = c.order[:0]
	clear(c.pending)
	c.lastFlush = time.Now()
	return batch
}

func (c *StreamCoalescer) deliver(batch []Event) {
	if c.onFlush == nil {
		return
	}
	for _, ev := range batch {
		c.onFlush(ev)
	}
}
