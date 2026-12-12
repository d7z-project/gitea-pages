package goja

import (
	"errors"
	"sync"
)

type closerGroup struct {
	mu      sync.Mutex
	closers []func() error
	closed  bool
}

func (c *closerGroup) AddCloser(closer func() error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = closer()
		return
	}
	c.closers = append(c.closers, closer)
	c.mu.Unlock()
}

func (c *closerGroup) Close() error {
	c.mu.Lock()
	pending := c.closers
	c.closers = nil
	c.closed = true
	c.mu.Unlock()
	var errs []error
	for i := len(pending) - 1; i >= 0; i-- {
		if err := pending[i](); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
