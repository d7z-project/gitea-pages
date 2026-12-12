# Gitea Pages v2

[简体中文](README_zh.md) · [Examples](examples/README.md) · [Goja API](examples/js/README.md) · [Server configuration](configs/gitea-pages.example.yaml)

Self-host static sites and JavaScript HTTP services from Gitea. Pages downloads versioned archives, serves them from local storage, and reports the active version and published domains to Gitea.

## Quick start

Run the included example from an extracted release. For a source checkout, first build the binaries with Go 1.27 or later and `make pages-preview gitea-pages`.

```sh
./pages-preview -dir examples/js/hello-world -watch
```

Open [localhost:8080](http://localhost:8080/) or the forwarded URL for port 8080. The example serves static HTML at `/` and a Goja handler at `/hello`. Save a change to reload the preview. If validation fails, the last working version stays online.

Preview runs independently of Gitea. It accepts any Host and lets scripts reach local and private networks. Use it with trusted code in a development environment.

## Publish a site

A static site can start with just `index.html`. To combine static files and a script, put the public files in `public/` and add a `.pages.yaml` at the site root.

```yaml
version: 1
services:
  api:
    runtime: goja
    entry: app/index.js
routes:
  - path: /api
    service: api
  - path: /
    static:
      root: public
```

Register a handler in `app/index.js`. A request to `/api/hello` returns `{"path":"/hello"}`.

```js
serve(request => http.json({ path: request.routePath }))
```

The longest matching route wins at a path segment boundary. Static files support HTTP caching. Script responses default to `Cache-Control: no-store`. Goja supports asynchronous handlers, streaming responses, SSE and WebSockets.

- [Configure routes, fallback pages and cache headers](examples/README.md#site-configuration)
- [Use the request context, background tasks and storage](examples/js/README.md)
- [Check the TypeScript declarations](typescript/globals.d.ts)

## Deploy the server

Production requires a Gitea instance that implements the [Pages sync protocol](https://github.com/go-gitea/gitea/pull/40071). Register a Pages instance in Gitea and save its token in a file readable by the server.

```sh
cp configs/gitea-pages.example.yaml configs/gitea-pages.local.yaml
```

Edit the [configuration](configs/gitea-pages.example.yaml) before starting the server.

| Setting | What to provide |
| --- | --- |
| `gitea.url` | Gitea base URL, including any installation subpath |
| `gitea.instance_token_file` | Path to the instance token |
| `gitea.pages_url` | Registered public root, such as `https://pages.example.net` |
| `gitea.data_namespace` | Stable identifier for this Gitea source in script backends |
| `data.directory` | A local data directory dedicated to this Pages instance |

```sh
./gitea-pages -config configs/gitea-pages.local.yaml
```

Configure wildcard DNS for `*.pages.example.net` and DNS for each custom domain. Terminate TLS at the reverse proxy, preserve the public Host and set `server.trusted_proxies` to the proxy addresses that supply forwarded headers.

| Site | Public address |
| --- | --- |
| Repository `docs/site` | `https://docs.pages.example.net/site/` |
| Owner site `docs/.pages` | `https://docs.pages.example.net/` |
| Authorized custom domain `www.example.org` | `https://www.example.org/` |

A failed update keeps the last working version on addresses that remain authorized. After an interrupted shutdown or an expired offline grace period, Pages syncs before restoring sites.

### Operations

| Area | Configuration and behavior |
| --- | --- |
| Health | The optional loopback listener provides `/live`, `/ready` and `/status`. Inspect `sites` for publication results and `scripts` for pool usage and memory pressure. |
| Storage | `data.max_release_storage_bytes` covers installed releases and temporary installation files. `server.static_cache` controls the in-memory file cache. |
| Error pages | Set `server.error_page` to an HTML template. Files in `server.assets.directory` are public at `/@gitea-pages/assets/` on every host, even during initial sync. [Template example](examples/README.md#error-pages) |
| Script capacity | Goja instances share the Go heap. Host buffer quotas apply to data in flight. Set `GOMEMLIMIT` for a process-wide soft limit. Sustained memory pressure triggers idle instance eviction and throttles new starts and large buffers. |
| Shared data | Instances serving the same Gitea source can share KV, files or events independently. Match the namespace and backend URL for the resource you want to share. [Backend examples](configs/gitea-pages.example.yaml) · [Event scope](examples/js/README.md#lifecycle-and-data) |

## Development

```sh
make fmt
make test lint check-examples
make check-types  # Node.js and npm
make release
```

`make check-types` checks the API declarations and server-side examples. `make release` bundles both binaries, the configuration template, guides, examples and TypeScript declarations in `dist/`.

## License

[Apache License 2.0](LICENSE). Code derived from Gitea carries its [MIT notice](LICENSES/MIT.txt).
