package goja

import (
	"container/list"
	"sync"
)

type closerGroup struct {
	mu      sync.Mutex
	closers list.List
	closed  bool
}

// A stream can finish long before its owning request or activation ends.
type streamCleanup struct {
	group *closerGroup
	entry *list.Element
}

func (c *closerGroup) AddCloser(closer func() error) {
	c.register(closer, nil)
}

func (c *closerGroup) register(closer func() error, cleanup *streamCleanup) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = closer()
		return
	}
	entry := c.closers.PushFront(closer)
	if cleanup != nil {
		cleanup.group, cleanup.entry = c, entry
	}
	c.mu.Unlock()
}

func (s *streamCleanup) detach() {
	if group := s.group; group != nil {
		group.mu.Lock()
		group.closers.Remove(s.entry)
		group.mu.Unlock()
		s.group, s.entry = nil, nil
	}
}

func (c *closerGroup) closeAll() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	for c.closers.Len() > 0 {
		closer := c.closers.Remove(c.closers.Front()).(func() error)
		c.mu.Unlock()
		_ = closer()
		c.mu.Lock()
	}
	c.mu.Unlock()
}
