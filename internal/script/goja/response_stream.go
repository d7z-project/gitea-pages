package goja

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

type responseChunk struct {
	data   []byte
	budget *script.Buffer
	result chan error
}

type responseStreamState struct {
	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{}
	queue  chan responseChunk

	// The VM owns the buffer until it hands the response to ServeHTTP.
	selected     bool
	mu           sync.Mutex
	pending      []responseChunk
	pendingBytes int
}

func (s *instance) installResponseStream(vm *goja.Runtime) error {
	return vm.Set("createStreamResponse", func(init ...goja.Value) *goja.Object {
		scope := s.scopes.current
		if scope == nil || scope.req == nil || scope.Err() != nil || scope.writer.IsWritten() {
			panic(argumentError(vm, "stream requires a live request"))
		}
		response := &webResponseState{owner: scope, status: http.StatusOK, headers: make(http.Header)}
		if len(init) > 0 {
			applyResponseInit(vm, response, init[0])
		}
		ctx, cancel := context.WithCancel(scope)
		stream := &responseStreamState{
			ctx: ctx, cancel: cancel,
			ready: make(chan struct{}), queue: make(chan responseChunk),
		}
		scope.streams = append(scope.streams, stream)
		scope.closers.AddCloser(stream.discard)
		response.stream = stream

		obj := vm.NewObject()
		send := func(value goja.Value) *goja.Promise {
			if ctx.Err() != nil {
				return rejectedPromise(vm, script.ErrStopped)
			}
			limit := s.host.Resources.Limits.MaxBufferBytes
			if !stream.selected {
				limit = min(limit, int64(1<<20-stream.pendingBytes))
			}
			b := s.host.Resources.Buffer()
			data, err := bodyBytesFromValue(vm, value, b, limit)
			if err != nil {
				return rejectedPromise(vm, err)
			}
			if !stream.selected {
				if len(data) == 0 {
					return resolvedPromise(vm, goja.Undefined())
				}
				stream.mu.Lock()
				defer stream.mu.Unlock()
				if ctx.Err() != nil || len(stream.pending) >= 256 {
					b.Release()
					return rejectedPromise(vm, script.ErrLimit)
				}
				stream.pending = append(stream.pending, responseChunk{data: data, budget: b})
				stream.pendingBytes += len(data)
				return resolvedPromise(vm, goja.Undefined())
			}
			return asyncVoidPromise(vm, s, b, func() error {
				chunk := responseChunk{data: data, result: make(chan error, 1)}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case stream.queue <- chunk:
					return <-chunk.result
				}
			})
		}
		_ = obj.Set("write", send)
		_ = obj.Set("flush", func() *goja.Promise { return send(nil) })
		_ = obj.Set("ready", func() *goja.Promise {
			if ctx.Err() != nil {
				return rejectedPromise(vm, script.ErrStopped)
			}
			return asyncVoidPromise(vm, s, nil, func() error {
				select {
				case <-stream.ready:
					return nil
				case <-ctx.Done():
					return script.ErrStopped
				}
			})
		})
		closeStream := func() *goja.Promise {
			cancel()
			return resolvedPromise(vm, goja.Undefined())
		}
		_ = obj.Set("abort", closeStream)
		_ = obj.Set("close", closeStream)
		defineClosedAccessor(obj, vm, func() bool { return ctx.Err() != nil })

		result := vm.NewObject()
		_ = result.Set("stream", obj)
		_ = result.Set("response", s.newResponseObject(vm, response))
		return result
	})
}

func (s *responseStreamState) discard() error {
	s.cancel()
	s.mu.Lock()
	for _, chunk := range s.pending {
		chunk.budget.Release()
	}
	s.pending = nil
	s.mu.Unlock()
	return nil
}

func (s *responseStreamState) serve(writer http.ResponseWriter) error {
	ctl := http.NewResponseController(writer)
	defer func() { _ = ctl.SetWriteDeadline(time.Time{}) }()
	write := func(data []byte) error {
		_ = ctl.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if len(data) > 0 {
			if n, err := writer.Write(data); err != nil {
				return err
			} else if n != len(data) {
				return io.ErrShortWrite
			}
		}
		return ctl.Flush()
	}
	if err := write(nil); err != nil {
		return err
	}
	close(s.ready)
	for len(s.pending) > 0 {
		chunk := s.pending[0]
		s.pending[0] = responseChunk{}
		s.pending = s.pending[1:]
		err := write(chunk.data)
		chunk.budget.Release()
		if err != nil {
			return err
		}
	}
	s.pending = nil
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case chunk := <-s.queue:
			err := write(chunk.data)
			chunk.result <- err
			if err != nil {
				return err
			}
		}
	}
}
