package goja

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/afero"
	"gopkg.d7z.net/gitea-pages/internal/script"
	"gopkg.d7z.net/middleware/kv"
	"gopkg.d7z.net/middleware/storage"
)

func TestBufferedHostOperations(t *testing.T) {
	root, err := storage.NewStorageFromURL("memory://")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := root.Child("repo")
	if err := files.MkdirAll(".", 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := kv.NewKVFromURL("memory://")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := afero.WriteFile(files, "large", []byte("123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	limits := script.Limits{MaxBufferBytes: 8, MaxInflightBytesPerInstance: 16, MaxInflightBytes: 16}
	if err := limits.Prepare(); err != nil {
		t.Fatal(err)
	}
	pool := script.NewPool(nil, limits, 1, 0)
	svc := startTestService(t, script.Host{Resources: pool.Resources(), Diagnostic: func(_ context.Context, _ string, trace string) {
		if trace != "" {
			t.Log(trace)
		}
	}, Files: files, Storage: files, RepoDB: script.NewDatabase(db)}, `
serve(async req => {
    if (new URL(req.url).pathname === "/body") return new Response(await req.text())
    const db = kv.repo("group")
    db.set("a","12345678")
    const data = new Uint8Array(32).fill(97)
    const slice = data.subarray(8,16)
    const first = new Response(slice)
    data[8]=98
    if (await first.text() !== "aaaaaaaa") throw new Error("view changed")
    for (const work of [
        () => fs.readSync("large"),
        () => fs.readText("large"),
        () => fs.list(),
        () => storage.readFileSync("large"),
        () => storage.readFile("large"),
        () => storage.readdir("."),
        () => storage.writeFileSync("file",data),
        () => storage.writeFile("file",data),
        () => new Response(data.buffer),
        () => new Request("http://test", {body: data}),
        () => new TextEncoder().encode("123456789"),
        () => Response.json("1234567"),
        () => db.list(10001),
        () => db.list(1),
        () => db.set("a","123456789"),
        () => http.stream().stream.write(data),
    ]) {
        try { await work(); return new Response("admitted", {status:409}) }
        catch (e) { if (e.code!=="LIMIT_EXCEEDED") throw new Error(work.toString()+" "+e+" "+e.code) }
    }
    const reader=fs.openReadable("large")
    let length=0
    for (;;) {
        const chunk=await reader.read()
        if (chunk.done) break
        length+=chunk.value.length
    }
    if (length!==9) throw new Error("chunked read")
    await storage.writeFile("file",slice)
    return new Response(await storage.readFile("file"))
})
`)
	for _, tc := range []struct {
		path, body string
		status     int
		want       string
	}{{"/", "", 200, "baaaaaaa"}, {"/body", "12345678", 200, "12345678"}, {"/body", "123456789", 413, ""}} {
		for _, chunked := range []bool{false, true} {
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://test"+tc.path, strings.NewReader(tc.body))
			if chunked {
				r.ContentLength = -1
			}
			svc.ServeHTTP(w, r)
			if w.Code != tc.status || tc.want != "" && w.Body.String() != tc.want {
				t.Fatalf("%s chunked=%v: %d %q", tc.path, chunked, w.Code, w.Body.String())
			}
			if st := pool.Stats(); st.InflightBytes != 0 || st.ShortTasks != 0 {
				t.Fatalf("after %s: %+v", tc.path, st)
			}
		}
	}
}

func TestGojaSourceLimits(t *testing.T) {
	files := afero.NewMemMapFs()
	var limits script.Limits
	if err := limits.Prepare(); err != nil {
		t.Fatal(err)
	}
	p := script.NewPool(nil, limits, 1, 0)
	if err := afero.WriteFile(files, "main.js", []byte(`require("./huge");serve(()=>http.text("ok"))`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(files, "huge.js", make([]byte, maxModuleBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"main.js", "huge.js"} {
		_, err := (Engine{}).Validate(t.Context(), script.Host{Resources: p.Resources(), Files: files, Background: t.Context()}, entry)
		if !errors.Is(err, script.ErrLimit) || p.Stats().InflightBytes != 0 {
			t.Fatalf("%s validation: %v, stats: %+v", entry, err, p.Stats())
		}
	}
}

func TestWebSocketMessageLimits(t *testing.T) {
	svc := startTestService(t, script.Host{}, `
serve(req=>{
 const {socket,response}=upgradeWebSocket(req)
 socket.onopen=async()=>{
    const large=new Uint8Array(1024*1024+1)
    try { await socket.send(large) }
    catch (err) {
        if (err.code!=="LIMIT_EXCEEDED") throw err
        await socket.send(large.subarray(0, 3))
    }
 }
 socket.onmessage = ({data}) => socket.send(data instanceof Uint8Array ? data : "wrong type")
 return response
})
`)
	server := httptest.NewServer(svc)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)
	if kind, data, err := conn.ReadMessage(); err != nil || kind != websocket.BinaryMessage || len(data) != 3 {
		t.Fatalf("visible range: %d bytes, %v", len(data), err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte{0, 255}); err != nil {
		t.Fatal(err)
	}
	if kind, data, err := conn.ReadMessage(); err != nil || kind != websocket.BinaryMessage || string(data) != "\x00\xff" {
		t.Fatalf("binary echo: %d %q, %v", kind, data, err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, make([]byte, maxWebSocketMessageBytes+1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("oversized message: %v", err)
	}
}
