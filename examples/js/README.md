# Goja HTTP services

A [service](hello-world/.pages.yaml) registers a handler with `serve()`. Its entry runs during publication validation and once per VM start. The default `on_demand` lifecycle starts on the first request. HTTP requests, SSE and WebSockets keep the instance alive until they finish.

```js
const app = http.router()
app.get("/hello", request => http.json({ path: request.routePath, version: page.meta.version }))
serve(app)
```

`request.url` preserves the public URL. For a service at `/api` in repository `demo`, a request to `/demo/api/hello` has `mountPath` equal to `/demo/api` and `routePath` equal to `/hello`.

## Lifecycle and data

Use [`page.onActivate(signal => ...)`](lifecycle/app/index.js) for work that starts after validation. The signal is cancelled on drain or idle shutdown. Choose `lifecycle: always_on` for work that must continue between requests.

| API | Scope |
| --- | --- |
| `fs` | Read-only files in the current artifact |
| [`storage`](storage) | Writable repository files. Use `{ mkdir: true }` to create missing parent directories. |
| [`kv.repo`](kv), `kv.org` | String values scoped to a repository or owner |
| [`event`](websocket-events), [`versionEvent`](version-events) | Live broadcasts for the repository or current artifact version |

## HTTP and streaming

Read each request or response body once. Starting a read sets `bodyUsed` immediately. To read a buffered body twice, call `clone()` before reading. Network bodies are single-reader streams. `http.withHeaders()` and the cookie helpers copy buffered responses and update streaming responses in place.

With [`http.stream()`](streaming-response), set the status and headers before returning `response`. Run the producer in an async task, await `stream.ready()` there, then await each write in order. Each write flushes a chunk. Close the stream in `finally`.

For editor type checking, use the [TypeScript declarations](../../typescript/globals.d.ts) with TypeScript 5.9 or later and `compilerOptions.lib` set to `["ES2022", "WebWorker"]`. This gives `event` its Pages broadcast type. Keep browser scripts in a separate DOM project.
