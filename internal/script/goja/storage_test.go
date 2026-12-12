package goja

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/afero"
	"gopkg.d7z.net/gitea-pages/internal/script"
	"gopkg.d7z.net/middleware/storage"
)

func TestActivationReleasesFileStreams(t *testing.T) {
	files, err := storage.NewStorageFromURL("memory://")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	s := startTestService(t, script.Host{Files: files, Storage: files}, `
let ready
page.onActivate(() => {
    ready = (async () => {
        const writer = storage.openWritable("memo")
        await writer.write("data")
        await writer.close()
        const reader = fs.openReadable("memo")
        while (!(await reader.read()).done) {}
        const missing = storage.openReadable("missing")
        try { await missing.read() } catch {}
        const early = storage.openReadable("memo")
        await early.cancel()
        return [writer, reader, missing, early].every(stream => stream.closed)
    })()
})
serve(async () => http.text(String(await ready)))`)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if w.Code != 200 || w.Body.String() != "true" {
		t.Fatalf("stream lifecycle: %d %q", w.Code, w.Body.String())
	}
}

type shortWriter struct{ closed int }

func (w *shortWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }
func (w *shortWriter) Close() error                { w.closed++; return nil }

func TestStreamShortWrite(t *testing.T) {
	writer := new(shortWriter)
	stream := &byteStream[io.WriteCloser]{handle: writer}
	var group closerGroup
	group.register(stream.close, &stream.cleanup)
	if _, err := stream.transfer([]byte("test"), writeChunk); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("write returned %v", err)
	}
	if group.closers.Len() != 0 || writer.closed != 1 {
		t.Fatal("failed write retained its file until drain")
	}
	if err := stream.close(); err != nil || writer.closed != 1 {
		t.Fatalf("close: %v, closed %d times", err, writer.closed)
	}
}

type failingReadStore struct{ storage.Storage }

type failingReadFile struct {
	afero.File
	failClose bool
}

func (f failingReadFile) Read(buf []byte) (int, error) {
	if f.failClose {
		return copy(buf, "ok"), nil
	}
	panic("backend detail")
}

func (f failingReadFile) Close() error {
	if f.failClose {
		panic("backend detail")
	}
	return nil
}

func (failingReadStore) Open(name string) (afero.File, error) {
	switch name {
	case "read", "close":
		return failingReadFile{failClose: name == "close"}, nil
	default:
		panic("backend detail")
	}
}

func TestAsyncBackendFailure(t *testing.T) {
	s := startTestService(t, script.Host{Files: failingReadStore{}}, `
serve(async () => {
    const open = fs.openReadable("open")
    const read = fs.openReadable("read")
    const closing = fs.openReadable("close")
    await closing.read()
    for (const operation of [() => fs.read("example"), () => open.read(), () => read.read(), () => closing.close()]) {
        try { await operation(); return http.error(500) }
        catch (e) { if (e.code !== "BACKEND_ERROR" || e.message !== "host operation failed") throw e }
    }
    return http.text(String(open.closed && read.closed && closing.closed))
})`)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if w.Code != 200 || w.Body.String() != "true" {
		t.Fatalf("backend failure: %d %q", w.Code, w.Body.String())
	}
}
