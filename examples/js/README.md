# Goja HTTP services

A [service](hello-world/.pages.yaml) registers a handler with `serve()`. Its entry runs during publication validation and once per VM start. HTTP-only services start on the first request. HTTP requests, SSE and WebSockets keep the instance alive until they finish.

```js
const app = http.router()
app.get("/hello", request => http.json({ path: request.routePath, version: page.meta.version }))
serve(app)
```

## Site and request information

`request.url` preserves the public URL. A service mounted at `/api` can receive both of these requests in the same VM.

| Address | `domainType` | `sitePath` | `mountPath` | `routePath` |
| --- | --- | --- | --- | --- |
| Repository `/demo/api/hello` | `default` | `/demo/` | `/demo/api` | `/hello` |
| Custom domain `/api/hello` | `custom` | `/` | `/api` | `/hello` |

Owner sites also have `sitePath` equal to `/`. Preview uses `domainType` equal to `preview`. Use `request.sitePath` for [links to site files](fetch/app/index.js) and `request.mountPath` for [redirects within a service](policies/app/main.js). The handler receives a `PageRequest`. Its `requestId` matches the server-generated `X-Request-ID` response header. Cloning a buffered request preserves these fields.

`page.meta` identifies the VM’s artifact. `page.service` describes the service name and runtime. Call [`page.status()`](lifecycle/app/index.js) for a fresh read-only snapshot of this site on this instance. Its `version` is the published digest. During a rollout, a draining VM keeps its original `page.meta.version` and sees `current: false`, even if the new release has the same digest.

| `page.status().state` | Meaning |
| --- | --- |
| `ready` | All configured addresses serve the active release. |
| `updating` | An existing release is serving while a new target awaits publication. |
| `degraded` | A publication or preview reload failed, or only some addresses are serving. |
| `unavailable` | No address serves a release. |

Check `published.default`, `published.custom` and `failure` for details. In preview, `page.meta.preview` is true and `page.meta.repoId`, `desiredVersion` and `lastSuccessfulSync` are null.

## Lifecycle and data

Register [`page.onActivate(signal => ...)`](lifecycle/app/index.js) to start work at publication or recovery. It runs once per live instance, including later cold starts. Validation evaluates the entry with read-only data access. Place writes, network calls and timers inside handlers or the activation callback. Each Pages process runs its own callbacks, so make shared writes idempotent.

Timers, pending host operations and event waits keep the background scope alive. When they finish, the signal aborts and unused subscriptions close. A pending Promise alone cannot keep an instance alive. Request timers end with their request. HTTP reuse lasts for `scripts.idle_timeout` after the last request or connection ends (15 minutes by default). Set it to `0s` to release the instance as soon as both requests and background work finish.

| API | Scope |
| --- | --- |
| `fs` | Read-only files in the current artifact |
| [`storage`](storage) | Writable repository files. Use `{ mkdir: true }` to create missing parent directories. |
| [`kv.repo`](kv), `kv.org` | String values scoped to a repository or owner |
| [`event`](websocket-events), [`versionEvent`](version-events) | Live broadcasts for the repository or current artifact version |

For cross-instance broadcasts, configure the same etcd cluster, event prefix and `gitea.data_namespace` on each instance. An active `event.load("messages")` receives messages for the same repository ID and key across releases. `versionEvent` also requires the same artifact digest. The default in-memory bus is local to one process. [Shared backend settings](../../configs/gitea-pages.example.yaml)

Use `storage.readdir(path, { withFileTypes: true })` for a directory listing with file names, paths, sizes, modes, modification times and file types. The [file manager](file-manager/app/index.js) uses this metadata to render the list without a separate `stat` call per file. Its upload limit is the smaller of `page.limits.maxRequestBodyBytes` and `page.limits.maxBufferBytes`.

## HTTP and streaming

Dynamic responses, including streams and SSE, default to `Cache-Control: no-store`. Set `Cache-Control` or `Expires` before returning the response to choose another policy. A [proxy](proxy) keeps the upstream policy unless the script supplies one.

Read each request or response body once. A read sets `bodyUsed` as soon as the runtime accepts it. If the task limit prevents a read from starting, the body remains available. To read a buffered body twice, call `clone()` before reading. Network bodies are single-reader streams. `http.withHeaders()` and the cookie helpers copy buffered responses and update streaming responses in place.

`http.redirect(location)` defaults to 302. For a permanent redirect that preserves the HTTP method, pass 308 as the second argument.

With [`http.stream()`](streaming-response), set the status and headers before returning `response`. Run the producer in an async task, await `stream.ready()` there, then await each write in order. Each write flushes a chunk. Close the stream in `finally`.

For [WebSockets](websocket/app/index.js), wait for `open` before sending and await each `send()`. Message handlers receive a string for text frames and a `Uint8Array` for binary frames. An overloaded service returns HTTP 503 with `Retry-After` before upgrading.

## Capacity and failures

`page.limits` exposes the configured request, stream, task and byte limits for this service. The default 128 requests and 256 streams allow up to 1,536 host tasks, including up to 1,024 long tasks. Each stream contributes four long task slots and each request adds four slots for short operations.

Use `openReadable` and `openWritable` for files larger than `maxBufferBytes`. Stream readers return at most 1 MiB per chunk. A WebSocket message can carry up to 1 MiB. Directory and KV listings return at most 10,000 entries. The event queue holds up to 256 messages or 16 MiB per topic and scope. Before returning a streaming response, buffer at most 256 chunks or 1 MiB.

Goja accepts up to 4 MiB per module and 64 MiB of source per instance. Each scope supports 1,024 timers, with a total of 16,384 per instance. A synchronous JS turn has 2 seconds and the handler has 15 seconds to return a response.

Catch exceptions from synchronous calls and use `try/catch` around awaited operations. Check the host error’s `code` for `LIMIT_EXCEEDED`, `BUSY`, `INVALID_ARGUMENT`, `CANCELED`, `TIMEOUT`, `EVENT_OVERFLOW` or `BACKEND_ERROR`. Close file streams in `finally` when you stop reading early. Reaching EOF or an I/O failure closes the stream automatically.

Handle failures in timer and socket callbacks locally. Start preview with `-debug` to capture callback errors in the request diagnostics.

If an event backlog overflows, the local queue delivers its earlier messages and the next `load()` rejects. Refresh state from storage or KV before subscribing again if you need to recover missed updates.

## Type checking

Run `make check-types` from the repository root to check the declarations and server-side examples. For editor type checking, use the [TypeScript declarations](../../typescript/globals.d.ts) with TypeScript 5.9 or later and `compilerOptions.lib` set to `["ES2022", "WebWorker"]`. This gives `event` its Pages broadcast type. Keep browser scripts in a separate DOM project.
