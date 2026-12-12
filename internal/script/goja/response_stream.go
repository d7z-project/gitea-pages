package goja

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

type responseChunk struct {
	data   []byte
	result chan error
}

type responseStreamState struct {
	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{}
	queue  chan responseChunk

	// The VM owns the buffer until it hands the response to ServeHTTP.
	selected     bool
	pending      [][]byte
	pendingBytes int
}

func installResponseStream(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState) error {
	return vm.Set("createStreamResponse", func(init ...goja.Value) *goja.Object {
		scope := runtime.current
		if scope == nil || scope.req == nil || scope.Err() != nil || scope.writer.IsWritten() {
			panic(vm.NewTypeError("stream requires a live request"))
		}
		ctx, cancel := context.WithCancel(scope)
		stream := &responseStreamState{
			ctx: ctx, cancel: cancel,
			ready: make(chan struct{}), queue: make(chan responseChunk),
		}
		scope.streams = append(scope.streams, stream)
		response := &webResponseState{owner: scope, status: http.StatusOK, headers: make(http.Header), stream: stream}
		if len(init) > 0 {
			applyResponseInit(vm, response, init[0])
		}

		obj := vm.NewObject()
		send := func(data []byte) *goja.Promise {
			if ctx.Err() != nil {
				return rejectedPromise(vm, errors.New("stream is closed"))
			}
			if !stream.selected {
				if len(data) == 0 {
					return resolvedPromise(vm, goja.Undefined())
				}
				if len(data) > 1<<20-stream.pendingBytes || len(stream.pending) >= 256 {
					return rejectedPromise(vm, errors.New("response stream buffer full"))
				}
				stream.pending = append(stream.pending, data)
				stream.pendingBytes += len(data)
				return resolvedPromise(vm, goja.Undefined())
			}
			return asyncVoidPromise(vm, loop, runtime, func() error {
				chunk := responseChunk{data: data, result: make(chan error, 1)}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case stream.queue <- chunk:
				}
				select {
				case err := <-chunk.result:
					return err
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}
		_ = obj.Set("write", func(chunk goja.Value) *goja.Promise {
			data, err := bodyBytesFromValue(vm, chunk)
			if err != nil {
				return rejectedPromise(vm, err)
			}
			return send(data)
		})
		_ = obj.Set("flush", func() *goja.Promise { return send(nil) })
		_ = obj.Set("ready", func() *goja.Promise {
			return asyncVoidPromise(vm, loop, runtime, func() error {
				select {
				case <-stream.ready:
					return nil
				case <-ctx.Done():
					return errors.New("stream is closed")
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
		_ = result.Set("response", newResponseObject(vm, loop, runtime, response))
		return result
	})
}

func (s *responseStreamState) serve(writer http.ResponseWriter) error {
	ctl := http.NewResponseController(writer)
	defer func() { _ = ctl.SetWriteDeadline(time.Time{}) }()
	write := func(data []byte) error {
		_ = ctl.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if len(data) > 0 {
			if _, err := writer.Write(data); err != nil {
				return err
			}
		}
		return ctl.Flush()
	}
	if err := write(nil); err != nil {
		return err
	}
	close(s.ready)
	for _, data := range s.pending {
		if err := write(data); err != nil {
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
