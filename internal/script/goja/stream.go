package goja

import (
	"errors"
	"io"
	"sync"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/spf13/afero"
)

const (
	defaultStreamChunkSize = 32 << 10
	maxStreamChunkSize     = 1 << 20
)

type readableStreamState struct {
	mu      sync.Mutex
	open    func() (io.ReadCloser, error)
	reader  io.ReadCloser
	closed  bool
	eof     bool
	reading bool
}

type writableStreamState struct {
	mu      sync.Mutex
	open    func() (io.WriteCloser, error)
	writer  io.WriteCloser
	closed  bool
	writing bool
}

func fileReadStream(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, closers *closerGroup, files afero.Fs, name string, options goja.Value) (*goja.Object, error) {
	var offset int64
	if !isNilish(options) {
		obj, ok := valueObject(vm, options)
		if !ok {
			return nil, errors.New("invalid read options")
		}
		offset, _ = objectInt64(obj, "offset")
	}
	stream := &readableStreamState{open: func() (io.ReadCloser, error) {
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
	closers.AddCloser(stream.close)
	return newReadableStreamObject(vm, loop, runtime, stream), nil
}

func newReadableStreamObject(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, state *readableStreamState) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("read", func(options ...goja.Value) *goja.Promise {
		size := defaultStreamChunkSize
		if len(options) > 0 {
			size = streamReadSize(vm, options[0])
		}
		type readResult struct {
			value []byte
			done  bool
		}
		return asyncValuePromise(vm, loop, runtime, func() (readResult, error) {
			value, done, err := state.read(size)
			return readResult{value: value, done: done}, err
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

func newWritableStreamObject(vm *goja.Runtime, loop *eventloop.EventLoop, runtime *runtimeState, state *writableStreamState) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("write", func(chunk goja.Value) *goja.Promise {
		data, err := bodyBytesFromValue(vm, chunk)
		if err != nil {
			return rejectedPromise(vm, err)
		}
		return asyncVoidPromise(vm, loop, runtime, func() error {
			return state.write(data)
		})
	})
	_ = obj.Set("flush", func() *goja.Promise {
		return resolvedPromise(vm, goja.Undefined())
	})
	closeStream := func() *goja.Promise { return syncVoidPromise(vm, state.close) }
	_ = obj.Set("abort", closeStream)
	_ = obj.Set("close", closeStream)
	defineClosedAccessor(obj, vm, state.isClosed)
	return obj
}

func streamReadSize(vm *goja.Runtime, value goja.Value) int {
	if isNilish(value) {
		return defaultStreamChunkSize
	}
	obj, ok := valueObject(vm, value)
	if !ok {
		return defaultStreamChunkSize
	}
	size, ok := objectInt64(obj, "size")
	if !ok || size <= 0 {
		return defaultStreamChunkSize
	}
	if size > maxStreamChunkSize {
		return maxStreamChunkSize
	}
	return int(size)
}

func (s *readableStreamState) read(size int) ([]byte, bool, error) {
	s.mu.Lock()
	if s.eof {
		s.mu.Unlock()
		return nil, true, nil
	}
	if s.closed {
		s.mu.Unlock()
		return nil, false, errors.New("stream is closed")
	}
	if s.reading {
		s.mu.Unlock()
		return nil, false, errors.New("concurrent read is not allowed")
	}
	if s.reader == nil {
		reader, err := s.open()
		if err != nil {
			s.closed = true
			s.mu.Unlock()
			return nil, false, err
		}
		s.reader = reader
	}
	reader := s.reader
	s.reading = true
	s.mu.Unlock()

	buf := make([]byte, size)
	n, err := reader.Read(buf)

	s.mu.Lock()
	s.reading = false
	if errors.Is(err, io.EOF) {
		s.eof = true
		closeErr := s.closeReaderLocked()
		s.mu.Unlock()
		return buf[:n], n == 0, closeErr
	}
	if err != nil {
		s.closed = true
		_ = s.closeReaderLocked()
		s.mu.Unlock()
		return nil, false, err
	}
	s.mu.Unlock()
	return buf[:n], false, nil
}

func (s *readableStreamState) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.closeReaderLocked()
}

func (s *readableStreamState) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.eof
}

func (s *readableStreamState) closeReaderLocked() error {
	if s.reader == nil {
		return nil
	}
	reader := s.reader
	s.reader = nil
	return reader.Close()
}

func (s *writableStreamState) write(data []byte) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("stream is closed")
	}
	if s.writing {
		s.mu.Unlock()
		return errors.New("concurrent write is not allowed")
	}
	if s.writer == nil {
		writer, err := s.open()
		if err != nil {
			s.closed = true
			s.mu.Unlock()
			return err
		}
		s.writer = writer
	}
	writer := s.writer
	s.writing = true
	s.mu.Unlock()

	_, err := writer.Write(data)

	s.mu.Lock()
	s.writing = false
	if err != nil {
		s.closed = true
		_ = s.closeWriterLocked()
	}
	s.mu.Unlock()
	return err
}

func (s *writableStreamState) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.closeWriterLocked()
}

func (s *writableStreamState) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *writableStreamState) closeWriterLocked() error {
	if s.writer == nil {
		return nil
	}
	writer := s.writer
	s.writer = nil
	return writer.Close()
}
