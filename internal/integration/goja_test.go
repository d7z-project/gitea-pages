package integration_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const mixedConfig = `version: 1
services:
  api:
    runtime: goja
    entry: app/main.js
routes:
  - path: /api
    service: api
  - path: /
    static:
      root: public
`

func TestGojaAsyncScopesAndStatic(t *testing.T) {
	pages := previewSite(t, map[string]string{
		".pages.yaml":       mixedConfig,
		"public/index.html": "hello static",
		"app/main.js": `
let hits = 0;
const router = http.router();
router.get("/count", async (request, ctx) => {
  const count = ++hits;
  await new Promise(resolve => setTimeout(resolve, Number(ctx.query.get("delay"))));
  return http.json({count, mount:request.mountPath, token:request.headers.get("X-Test"), version:page.meta.version});
});
serve(router);
`,
	})
	req := func(addr string) *http.Request { return httptest.NewRequest(http.MethodGet, addr, nil) }
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, req("http://localhost:8080/"))
	if w.Code != 200 || w.Body.String() != "hello static" || w.Header().Get("ETag") == "" {
		t.Fatalf("static response: %d %q", w.Code, w.Body.String())
	}
	etag := w.Header().Get("ETag")
	cond := req("http://preview.example.net/")
	cond.Header.Set("If-None-Match", etag)
	w = httptest.NewRecorder()
	pages.ServeHTTP(w, cond)
	if w.Code != 304 {
		t.Fatalf("conditional HTTP: %d", w.Code)
	}
	const n = 24
	var wg sync.WaitGroup
	seen := make(chan int, n)
	for i := range n {
		wg.Go(func() {
			token := strconv.Itoa(i)
			r := req(fmt.Sprintf("http://localhost:8080/api/count?delay=%d", (i%7)*3))
			r.Header.Set("X-Test", token)
			response := httptest.NewRecorder()
			pages.ServeHTTP(response, r)
			var found struct {
				Count                 int
				Mount, Token, Version string
			}
			if err := json.Unmarshal(response.Body.Bytes(), &found); err != nil || response.Code != 200 || found.Mount != "/api" || found.Token != token || len(found.Version) != 64 {
				t.Errorf("request %d: %d %s", i, response.Code, response.Body.String())
				return
			}
			seen <- found.Count
		})
	}
	wg.Wait()
	close(seen)
	hits := map[int]bool{}
	for i := range seen {
		if i < 1 || i > n || hits[i] {
			t.Errorf("counter %d", i)
		}
		hits[i] = true
	}
	if len(hits) != n {
		t.Fatalf("counter only recorded %d requests", len(hits))
	}
	for _, url := range []string{"http://preview.example.net/app/main.js", "http://preview.example.net/apix"} {
		w := httptest.NewRecorder()
		pages.ServeHTTP(w, req(url))
		if w.Code != 404 {
			t.Errorf("%s: %d", url, w.Code)
		}
	}
}

func TestGojaEventsStorageAndStreams(t *testing.T) {
	pages := previewSite(t, map[string]string{".pages.yaml": mixedConfig, "public/index.html": "html", "app/main.js": `
const router = http.router()
router.get("/events", request => {
 const {stream,response}=http.sse()
 const next=event.load("test")
 void (async () => {
    try { await stream.send("ready"); await stream.send(await next); }
    finally { stream.close() }
 })()
 return response
})
router.post("/publish", async request => {
 const value=await request.text()
 await storage.writeFile("message",value)
 kv.repo("test").set("last",value)
 await event.put("test",value)
 return http.noContent()
})
router.get("/ws", request=>{
 const {socket,response}=upgradeWebSocket(request)
 socket.addEventListener("message", async e=>{
    await socket.send(e.data + ":" + await storage.readFile("message","utf8") + ":" + kv.repo("test").get("last"))
 })
 return response
})
serve(router)
`})
	server := httptest.NewServer(pages)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 5 * time.Second
	res, err := client.Get(server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	if !scan.Scan() || scan.Text() != "data: ready" {
		t.Fatalf("first event: %q %v", scan.Text(), scan.Err())
	}
	sent, err := client.Post(server.URL+"/api/publish", "text/plain", strings.NewReader("message"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(sent.Body)
	sent.Body.Close()
	if sent.StatusCode != http.StatusNoContent {
		t.Fatalf("publish: %d %s", sent.StatusCode, body)
	}
	for scan.Scan() && scan.Text() == "" {
	}
	if scan.Text() != "data: message" {
		t.Fatalf("second event: %q %v", scan.Text(), scan.Err())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/api/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	if err = conn.WriteMessage(websocket.TextMessage, []byte("echo")); err != nil {
		t.Fatal(err)
	}
	_, echo, err := conn.ReadMessage()
	if err != nil || string(echo) != "echo:message:message" {
		t.Fatalf("websocket: %q %v", echo, err)
	}
}

func TestGojaResponseLifecycle(t *testing.T) {
	pages := previewSite(t, map[string]string{".pages.yaml": mixedConfig, "public/index.html": "html", "app/main.js": `
const router = http.router()
router.get("/stream", async () => {
  const {stream, response} = http.stream({status: 201})
  response.headers.set("X-Stream", "ready")
  const outgoing = await http.withHeaders(response, {"Cache-Control": "no-store"})
  await stream.write("first")
  await stream.close()
  return outgoing
})
router.get("/invalid", async () => {
  const {stream, response} = http.stream({status: 700})
  await stream.close()
  return response
})
router.get("/headers", async () => {
  const headers = new Headers([["X-Test", "one"], ["x-test", "two"]])
  const original = http.text(headers.get("x-test"), {headers})
  const next = await http.setCookie(original, "first", "1")
  if (original.bodyUsed) throw new Error("helper consumed the source")
  return http.setCookie(next, "second", "2")
})
router.get("/body", async () => {
  const encoded = new TextEncoder().encode("_abc_")
  const response = new Response(encoded.subarray(1, 4))
  encoded.fill(0)
  const copy = response.clone()
  const pending = response.bytes()
  const claimed = response.bodyUsed
  const bytes = await pending
  const first = bytes[0]
  bytes[0] = 0
  let locked = false
  try { response.clone() } catch { locked = true }
  return Response.json([claimed, locked, bytes instanceof Uint8Array, first, await copy.text()], {headers: {"X-Test": "json"}})
})
serve(router)
`})
	for _, tc := range []struct {
		path                string
		status              int
		header, value, body string
	}{
		{"stream", 201, "X-Stream", "ready", "first"},
		{"invalid", 500, "", "", ""},
		{"headers", 200, "X-Test", "one", "one, two"},
		{"body", 200, "Content-Type", "application/json", `[true,true,true,97,"abc"]`},
	} {
		w := httptest.NewRecorder()
		pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/"+tc.path, nil))
		if tc.path == "headers" && strings.Join(w.Result().Header.Values("Set-Cookie"), ",") != "first=1,second=2" {
			t.Errorf("cookies: %v", w.Result().Header.Values("Set-Cookie"))
		}
		if w.Code != tc.status || tc.header != "" && w.Result().Header.Get(tc.header) != tc.value || tc.body != "" && w.Body.String() != tc.body {
			t.Errorf("%s: %d %v %q", tc.path, w.Code, w.Result().Header, w.Body.String())
		}
	}
}

func TestGojaCandidateCannotWriteUserData(t *testing.T) {
	pages := previewSite(t, map[string]string{".pages.yaml": mixedConfig, "public/index.html": "html", "app/main.js": `
let blocked = 0
try { storage.writeFileSync("candidate","leaked") } catch { blocked++ }
try { kv.repo("data").set("candidate","leaked") } catch { blocked++ }
page.onActivate(() => { kv.repo("data").set("ready","yes") })
serve(() => http.json([blocked, storage.existsSync("candidate"), kv.repo("data").get("candidate"), kv.repo("data").get("ready")]))
`})
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://preview.example.net/api", nil))
	if w.Code != 200 || w.Body.String() != `[2,false,null,"yes"]` {
		t.Fatalf("candidate isolation: %d %s", w.Code, w.Body.String())
	}
}

func TestGojaExecutionLimitKeepsStaticAvailable(t *testing.T) {
	pages := previewSite(t, map[string]string{
		".pages.yaml":       mixedConfig,
		"public/index.html": "available",
		"app/main.js":       `serve(() => { while (true) {} })`,
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://preview.example.net/api", nil))
		done <- w
	}()
	w := httptest.NewRecorder()
	pages.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://preview.example.net/", nil))
	if w.Code != http.StatusOK || w.Body.String() != "available" {
		t.Fatalf("static site blocked: %d %q", w.Code, w.Body.String())
	}
	select {
	case res := <-done:
		if res.Code != http.StatusGatewayTimeout && res.Code != http.StatusServiceUnavailable {
			t.Fatalf("infinite script returned %d %q", res.Code, res.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("VM execution watchdog did not return")
	}
}

func TestStorageCopyPreservesSource(t *testing.T) {
	pages := previewSite(t, map[string]string{
		".pages.yaml":       mixedConfig,
		"public/index.html": "site",
		"app/main.js": `serve(async () => {
			await storage.writeFile("memo.txt", "working")
			await storage.copyFile("memo.txt", "/memo.txt")
			storage.copyFileSync("/memo.txt", "memo.txt")
			storage.mkdirSync("archive")
			await storage.copyFile("memo.txt", "archive/other.txt")
			storage.renameSync("archive/other.txt", "archive/saved.txt")
			const result = await storage.readFile("archive/saved.txt", "utf8")
			await storage.rm("archive", { recursive: true })
			return http.text(result)
		})`,
	})
	response := httptest.NewRecorder()
	pages.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://localhost/api", nil))
	if response.Code != http.StatusOK || response.Body.String() != "working" {
		t.Fatalf("copied file: %d %q", response.Code, response.Body.String())
	}
}
