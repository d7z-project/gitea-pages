# Pages examples

Run an example from the extracted release or build the preview binary with `make pages-preview` in a source checkout.

```sh
./pages-preview -dir examples/js/file-manager -watch
```

Open [localhost:8080](http://localhost:8080/) or the forwarded URL for port 8080. Source checkouts also support targets such as `make examples/js/file-manager` and `make check-examples`.

## Preview options

| Option | Effect |
| --- | --- |
| `-dir PATH` | Read a site from this directory. Defaults to the current directory. |
| `-check` | Validate the site and script entries, then exit. |
| `-watch` | Reload on file changes. A failed reload keeps the last working site. |
| `-owner demo -repo site` | Set the owner and serve at `/site/`. The default repository `.pages` serves at `/`. |
| `-data-dir PATH` | Keep KV and files across restarts in a directory outside the site. The default preview is temporary. |
| `-listen IP:PORT` | Bind the preview listener. Defaults to `127.0.0.1:8080`. |
| `-debug` | Enable diagnostics on loopback. Use the logged management URL and request `/debug/{id}` with the response’s `X-Request-ID`. |

Preview accepts any Host, trusts forwarded headers from loopback proxies and allows local fetches. Browser requests use a development policy that accepts same-origin WebSockets and allows cross-origin HTTP reads without credentials. Diagnostics retain request summaries, plain-text samples and script logs for up to ten minutes.

## Site configuration

Without `.pages.yaml`, Pages serves the site root with `index.html` and an optional `404.html`. For explicit routes, use a single YAML document with `version: 1` (up to 128 KiB, 128 routes and 32 services). See [static routing](static/routing/.pages.yaml) and [a mixed site](js/hello-world/.pages.yaml).

- Each route has a unique `path` and one target, either `static` or `service`. The longest matching path prefix wins at a segment boundary.
- Static paths are relative to `static.root` (default `.`). `index` defaults to `index.html`. A directory request redirects to the trailing slash and preserves its query string.
- `spa_fallback` serves an existing HTML file for missing, extensionless paths when the request accepts `text/html`. `not_found` serves an existing file with status 404.
- A service declares `runtime: goja` and a relative `entry` outside the public roots. Mount each service by name. See [Goja services](js/README.md).

### Production browser policy

The optional `security` section applies to all routes. By default, Pages allows same-origin browser requests, passes cookies over HTTPS and sets `Cross-Origin-Resource-Policy: same-origin`. For a cross-origin frontend, list its exact origin.

```yaml
security:
  cors:
    origins: ["https://app.example.net"]
    methods: [GET, POST, OPTIONS]
    headers: [content-type, authorization]
    expose: [X-Request-ID]
    credentials: true
    max_age: 600
  cookies:
    enabled: true
    require_https: true
    allow_cross_origin: true
  headers:
    cross_origin_resource_policy: same-origin
    frame_options: SAMEORIGIN
```

## Static sites

| Example | Demonstrates |
| --- | --- |
| [hello-world](static/hello-world) | Serving an artifact without a configuration file |
| [routing](static/routing) | Static mounts, an SPA fallback, and a custom 404 response |

## JavaScript services

| Example | Demonstrates |
| --- | --- |
| [hello-world](js/hello-world) | Text and JSON handlers |
| [router](js/router) | Methods, path parameters, and query strings |
| [http-helpers](js/http-helpers) | Reading forms, displaying cookie values as text, and setting headers |
| [policies](js/policies) | Redirects, blocked routes, and rendering an artifact file |
| [lifecycle](js/lifecycle) | Starting a resident service with a background task and an abort signal |
| [timers](js/timers) | Timers and asynchronous handlers |
| [fetch](js/fetch) | Fetching an asset over HTTP |
| [proxy](js/proxy) | Streaming requests and responses through an upstream |
| [streaming-response](js/streaming-response) | Waiting for response headers and streaming three chunks one second apart |
| [sse](js/sse) | Sending five events one second apart |
| [websocket](js/websocket) | Echoing WebSocket messages in arrival order |
| [websocket-events](js/websocket-events) | Broadcasting messages in each sender's order, one second apart |
| [version-events](js/version-events) | Pacing broadcasts within one artifact version |
| [file-stream](js/file-stream) | Reading an artifact file in chunks |
| [storage](js/storage) | Reading and writing persistent files |
| [file-manager](js/file-manager) | Browsing, uploading, downloading and managing workspace files in the browser |
| [kv](js/kv) | A repository counter read at `/get` and incremented at `/put` |

The fetch example calls its own listener. Start it in one terminal.

```sh
./pages-preview -dir examples/js/fetch
```

In another terminal, run

```sh
curl http://localhost:8080/inspect
```

[Goja runtime](js/README.md) · [TypeScript API](../typescript/globals.d.ts)
