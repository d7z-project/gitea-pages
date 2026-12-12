package goja

import (
	"errors"
	"io"
	"sync"

	"github.com/dop251/goja"
	"github.com/spf13/afero"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

const (
	defaultStreamChunkSize = 32 << 10
	maxStreamChunkSize     = 1 << 20
)

// A stream has one lazy opener or an already open body. Reads and writes
// share admission, cancellation and ownership of the underlying handle.
type byteStream[T io.Closer] struct {
	mu                sync.Mutex
	cleanup           streamCleanup
	open              func() (T, error)
	handle            T
	closed, busy, eof bool
}

func (s *instance) fileReadStream(vm *goja.Runtime, files afero.Fs, name string, options goja.Value) *goja.Object {
	opts, err := optionsObject(options)
	if err != nil {
		panic(hostError(vm, err))
	}
	offset, _ := objectInt64(opts, "offset")
	stream := &byteStream[io.ReadCloser]{open: func() (io.ReadCloser, error) {
		reader, err := files.Open(name)
		if err != nil {
			return nil, err
		}
		if offset > 0 {
			if _, err := reader.Seek(offset, io.SeekStart); err != nil {
				_ = reader.Close()
				return nil, err
			}
		}
		return reader, nil
	}}
	s.currentScope(vm).closers.register(stream.close, &stream.cleanup)
	return s.newReadableStreamObject(vm, stream)
}

func (s *instance) newReadableStreamObject(vm *goja.Runtime, state *byteStream[io.ReadCloser]) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("read", func(options goja.Value) *goja.Promise {
		opts, err := optionsObject(options)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		size, _ := objectInt64(opts, "size")
		if size <= 0 {
			size = defaultStreamChunkSize
		}
		type readResult struct {
			value []byte
			done  bool
		}
		size = min(size, maxStreamChunkSize, s.host.Resources.Limits.MaxBufferBytes)
		budget := s.host.Resources.Buffer()
		if err := budget.Grow(size); err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncValuePromise(vm, s, budget, func() (readResult, error) {
			buf := make([]byte, size)
			n, err := state.transfer(buf, io.ReadCloser.Read)
			if err != nil && !errors.Is(err, io.EOF) {
				return readResult{}, err
			}
			return readResult{value: buf[:n], done: err != nil && n == 0}, nil
		}, func(vm *goja.Runtime, result readResult) (goja.Value, error) {
			payload := map[string]any{"done": result.done}
			if !result.done {
				payload["value"] = uint8ArrayValue(vm, result.value)
			}
			return vm.ToValue(payload), nil
		})
	})
	closeStream := func() *goja.Promise { return syncVoidPromise(vm, state.close) }
	_ = obj.Set("cancel", closeStream)
	_ = obj.Set("close", closeStream)
	defineClosedAccessor(obj, vm, state.isClosed)
	return obj
}

func (s *instance) newWritableStreamObject(vm *goja.Runtime, state *byteStream[io.WriteCloser]) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("write", func(chunk goja.Value) *goja.Promise {
		if !s.active.Load() {
			return rejectedPromise(vm, script.ErrStopped)
		}
		b := s.host.Resources.Buffer()
		data, err := bodyBytesFromValue(vm, chunk, b, s.host.Resources.Limits.MaxBufferBytes)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncVoidPromise(vm, s, b, func() error {
			_, err := state.transfer(data, writeChunk)
			return err
		})
	})
	_ = obj.Set("flush", func() *goja.Promise {
		if state.isClosed() {
			return rejectedPromise(vm, script.ErrStopped)
		}
		return resolvedPromise(vm, goja.Undefined())
	})
	closeStream := func() *goja.Promise { return syncVoidPromise(vm, state.close) }
	_ = obj.Set("abort", closeStream)
	_ = obj.Set("close", closeStream)
	defineClosedAccessor(obj, vm, state.isClosed)
	return obj
}

func writeChunk(w io.WriteCloser, data []byte) (int, error) {
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

func (s *byteStream[T]) transfer(data []byte, do func(T, []byte) (int, error)) (int, error) {
	s.mu.Lock()
	switch {
	case s.eof:
		s.mu.Unlock()
		return 0, io.EOF
	case s.closed:
		s.mu.Unlock()
		return 0, script.ErrStopped
	case s.busy:
		s.mu.Unlock()
		return 0, invalidArgument("concurrent stream operation")
	}
	if s.open != nil {
		handle, err := script.RunOperation(s.open)
		if err != nil {
			_ = s.closeLocked()
			s.mu.Unlock()
			return 0, err
		}
		s.handle, s.open = handle, nil
	}
	handle := s.handle
	s.busy = true
	s.mu.Unlock()

	// Let Close interrupt blocked I/O. Convert backend panics here so the
	// same cleanup runs for every failed transfer.
	n, err := script.RunOperation(func() (int, error) { return do(handle, data) })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy = false
	if err != nil {
		s.eof = errors.Is(err, io.EOF)
		if closeErr := s.closeLocked(); s.eof && closeErr != nil {
			return 0, closeErr
		}
	}
	return n, err
}

func (s *byteStream[T]) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *byteStream[T]) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *byteStream[T]) closeLocked() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.cleanup.detach()
	if s.open != nil {
		s.open = nil
		return nil
	}
	handle := s.handle
	var zero T
	s.handle = zero
	// Explicit close and scope cleanup both run outside the async worker.
	_, err := script.RunOperation(func() (struct{}, error) { return struct{}{}, handle.Close() })
	return err
}
