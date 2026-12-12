package goja

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

var errRuntimeClosing = errors.New("runtime is closing")

type runtimeState struct {
	taskMu  sync.Mutex
	closing atomic.Bool
	execute func(*requestScope, func())
	current *requestScope // accessed only on the VM loop
	limit   chan struct{}
	tasks   sync.WaitGroup
}

func (r *runtimeState) startTask() bool {
	if r == nil {
		return false
	}
	r.taskMu.Lock()
	defer r.taskMu.Unlock()
	if r.closing.Load() {
		return false
	}
	if r.limit != nil {
		select {
		case r.limit <- struct{}{}:
		default:
			return false
		}
	}
	r.tasks.Add(1)
	return true
}

func (r *runtimeState) finishTask() {
	if r == nil {
		return
	}
	r.tasks.Done()
	if r.limit != nil {
		<-r.limit
	}
}

func (r *runtimeState) beginClosing() {
	if r == nil {
		return
	}
	r.taskMu.Lock()
	r.closing.Store(true)
	r.taskMu.Unlock()
}

func (r *runtimeState) runOnLoop(loop *eventloop.EventLoop, fn func(*goja.Runtime)) {
	if r != nil && r.closing.Load() {
		return
	}
	loop.RunOnLoop(func(vm *goja.Runtime) {
		if r != nil && r.closing.Load() {
			return
		}
		if r.execute != nil {
			r.execute(nil, func() { fn(vm) })
		} else {
			fn(vm)
		}
	})
}
