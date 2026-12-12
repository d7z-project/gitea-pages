package script

import (
	"cmp"
	"errors"
	"io"
	"math"
	"net/http"
	"sync"
	"sync/atomic"

	"gopkg.d7z.net/gitea-pages/internal/httpserver"
)

const MaxEntries = 10000

type Limits struct {
	MaxRequestsPerInstance      int   `yaml:"max_requests_per_instance"`
	MaxStreamsPerInstance       int   `yaml:"max_streams_per_instance"`
	MaxBufferBytes              int64 `yaml:"max_buffer_bytes"`
	MaxInflightBytesPerInstance int64 `yaml:"max_inflight_bytes_per_instance"`
	MaxInflightBytes            int64 `yaml:"max_inflight_bytes"`
}

func (l *Limits) Prepare() error {
	l.MaxRequestsPerInstance = cmp.Or(l.MaxRequestsPerInstance, 128)
	l.MaxStreamsPerInstance = cmp.Or(l.MaxStreamsPerInstance, 256)
	l.MaxBufferBytes = cmp.Or(l.MaxBufferBytes, 64<<20)
	l.MaxInflightBytesPerInstance = cmp.Or(l.MaxInflightBytesPerInstance, 512<<20)
	l.MaxInflightBytes = cmp.Or(l.MaxInflightBytes, 4<<30)
	switch {
	case l.MaxRequestsPerInstance < 1:
		return errors.New("scripts.max_requests_per_instance must be positive")
	case l.MaxStreamsPerInstance < 1:
		return errors.New("scripts.max_streams_per_instance must be positive")
	case l.MaxRequestsPerInstance > math.MaxInt/4-l.MaxStreamsPerInstance:
		return errors.New("scripts request and stream limits overflow the task count")
	case l.MaxBufferBytes < 1 || l.MaxBufferBytes > math.MaxInt-1:
		return errors.New("scripts.max_buffer_bytes must fit a positive buffer size")
	case l.MaxInflightBytesPerInstance < l.MaxBufferBytes:
		return errors.New("scripts.max_inflight_bytes_per_instance must cover scripts.max_buffer_bytes")
	case l.MaxInflightBytes < l.MaxInflightBytesPerInstance:
		return errors.New("scripts.max_inflight_bytes must cover scripts.max_inflight_bytes_per_instance")
	}
	return nil
}

func (l Limits) LongTasks() int { return 4 * l.MaxStreamsPerInstance }
func (l Limits) Tasks() int     { return l.LongTasks() + 4*l.MaxRequestsPerInstance }

// usage belongs to one pool, including validation and retiring instances.
type usage struct {
	bytes, requests, streams, short, long, rejected atomic.Int64
	pressure                                        atomic.Bool
}

type Resources struct {
	Limits                         Limits
	total                          *usage
	closing                        atomic.Bool
	tasks                          sync.WaitGroup
	mu                             sync.Mutex
	requests, streams, short, long int
	bytes                          int64
}

func (r *Resources) StartTasks(n int, long bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Closing() {
		return ErrStopped
	}
	if n > r.Limits.Tasks()-r.short-r.long || long && n > r.Limits.LongTasks()-r.long {
		r.total.rejected.Add(1)
		return ErrTaskLimit
	}
	r.tasks.Add(n)
	if long {
		r.long += n
		r.total.long.Add(int64(n))
	} else {
		r.short += n
		r.total.short.Add(int64(n))
	}
	return nil
}

func (r *Resources) FinishTasks(n int, long bool) {
	r.mu.Lock()
	if long {
		r.long -= n
		r.total.long.Add(-int64(n))
	} else {
		r.short -= n
		r.total.short.Add(-int64(n))
	}
	r.mu.Unlock()
	r.tasks.Add(-n)
}

func (r *Resources) Closing() bool { return r.closing.Load() }

func (r *Resources) Stop() {
	r.mu.Lock()
	r.closing.Store(true)
	r.mu.Unlock()
}

func (r *Resources) Wait() { r.tasks.Wait() }

// Writer switches admission classes before the first byte or protocol upgrade.
type Writer struct {
	*httpserver.ScriptResponseWriter
	resources *Resources
	streaming bool
	scratch   *Buffer
}

func (w *Writer) BeginStream() error {
	r := w.resources
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Closing() {
		return ErrStopped
	}
	if w.streaming {
		return nil
	}
	if r.streams >= r.Limits.MaxStreamsPerInstance {
		r.total.rejected.Add(1)
		return ErrBusy
	}
	r.streams++
	r.requests--
	r.total.streams.Add(1)
	r.total.requests.Add(-1)
	w.streaming = true
	return nil
}

// TransferBuffer reserves the copy buffer before a proxy or a streaming
// response commits its headers. The reservation ends with the request.
func (w *Writer) TransferBuffer() ([]byte, error) {
	size := min(32<<10, w.resources.Limits.MaxBufferBytes)
	if w.scratch != nil {
		return nil, ErrBusy
	}
	b := w.resources.Buffer()
	if err := b.Grow(size); err != nil {
		return nil, err
	}
	w.scratch = b
	return make([]byte, size), nil
}

func (r *Resources) ServeHTTP(instance Instance, out http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	if r.requests >= r.Limits.MaxRequestsPerInstance {
		r.mu.Unlock()
		r.total.rejected.Add(1)
		WriteError(out, req, ErrBusy)
		return
	}
	r.requests++
	r.total.requests.Add(1)
	r.mu.Unlock()
	w := &Writer{ScriptResponseWriter: &httpserver.ScriptResponseWriter{ResponseWriter: out}, resources: r}
	defer func() {
		w.scratch.Release()
		r.mu.Lock()
		if w.streaming {
			r.streams--
			r.total.streams.Add(-1)
		} else {
			r.requests--
			r.total.requests.Add(-1)
		}
		r.mu.Unlock()
	}()
	instance.Serve(w, req)
}

// Buffer tracks a single operation. Its owner passes it along with the data
// until delivery, cancellation or discard.
type Buffer struct {
	r           *Resources
	size, limit int64
}

func (r *Resources) Buffer() *Buffer { return &Buffer{r: r, limit: r.Limits.MaxBufferBytes} }

// SourceBuffer uses the engine's source limit and shares the same in-flight budget.
func (r *Resources) SourceBuffer(limit int64) *Buffer {
	return &Buffer{r: r, limit: limit}
}

func (b *Buffer) Grow(n int64) error {
	if n == 0 {
		return nil
	}
	r := b.r
	if n < 0 || n > b.limit-b.size {
		r.total.rejected.Add(1)
		return ErrLimit
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > r.Limits.MaxInflightBytesPerInstance-r.bytes || r.total.pressure.Load() && b.size+n > 1<<20 {
		r.total.rejected.Add(1)
		return ErrBusy
	}
	for {
		used := r.total.bytes.Load()
		if n > r.Limits.MaxInflightBytes-used {
			r.total.rejected.Add(1)
			return ErrBusy
		}
		if r.total.bytes.CompareAndSwap(used, used+n) {
			break
		}
	}
	b.size += n
	r.bytes += n
	return nil
}

func (b *Buffer) Release() {
	if b == nil || b.size == 0 {
		return
	}
	b.r.mu.Lock()
	b.r.bytes -= b.size
	b.r.total.bytes.Add(-b.size)
	b.size = 0
	b.r.mu.Unlock()
}

// Scratch space is reused for probing readers with unknown lengths. Only
// bytes retained in the result are charged to the operation.
var readScratch = sync.Pool{New: func() any { return new([32 << 10]byte) }}

// ReadAll charges known lengths up front. Probe one byte at a full boundary
// so an exact fit succeeds, including chunked responses.
func (b *Buffer) ReadAll(reader io.Reader, expected, limit int64) ([]byte, error) {
	limit = min(limit, b.limit)
	if expected > limit {
		return nil, ErrLimit
	}
	if expected > 0 {
		if err := b.Grow(expected); err != nil {
			return nil, err
		}
	}
	dst := make([]byte, 0, max(expected, 0))
	var scratch *[32 << 10]byte
	for {
		left := limit - int64(len(dst))
		var chunk []byte
		if int64(len(dst)) < expected {
			chunk = dst[len(dst):expected]
		} else {
			if scratch == nil {
				scratch = readScratch.Get().(*[32 << 10]byte)
				defer readScratch.Put(scratch)
			}
			chunk = scratch[:min(int64(len(scratch)), left+1)]
		}
		n, err := reader.Read(chunk)
		if int64(n) > left {
			return nil, ErrLimit
		}
		if extra := int64(len(dst)+n) - b.size; extra > 0 {
			if e := b.Grow(extra); e != nil {
				return nil, e
			}
		}
		dst = append(dst, chunk[:n]...)
		if errors.Is(err, io.EOF) {
			return dst, nil
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
}
