# Gitea Pages v2

[简体中文](README_zh.md)

Self-hosted publishing for static websites and JavaScript HTTP services. Gitea Pages pulls versioned site archives from Gitea and reports which version is live on each default or custom domain. The production server requires a Gitea instance that implements the Pages sync protocol. [Gitea PR #40071](https://github.com/go-gitea/gitea/pull/40071)

## Features

- Static sites with directory index files, custom 404 pages, SPA fallback, and a bounded in-memory cache.
- Goja services with async HTTP handlers, streaming responses, server-sent events, and WebSockets.
- Automatic sync and local publication of site archives, with a configurable disk limit.
- Local preview with reload on file changes. Use it without a Gitea server.

## Quick start

From an extracted release, run the included example. For a source checkout, first run `make pages-preview gitea-pages` at the repository root with Go 1.27 or newer.

```sh
./pages-preview -dir examples/js/hello-world -watch
```

Open [localhost:8080](http://localhost:8080/) or the forwarded URL for port 8080 in Codespaces. The example serves static files at `/` and a Goja handler at `/hello`. Preview accepts any Host and allows scripts to reach local and private networks. Use it in a trusted development environment. [Preview options and examples](examples/README.md)

## Site configuration

A static site can start with just `index.html`. To add a service, put public files in `public/` and create `.pages.yaml` at the site root.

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
serve(request => http.json({ path: request.routePath }));
```

The longest route matching complete path segments wins. Keep script entries outside static directories. Goja starts on demand and shuts down after `scripts.idle_timeout`. [Site configuration](examples/README.md#site-configuration) · [Goja services](examples/js/README.md) · [TypeScript declarations](typescript/globals.d.ts)

## Deployment

Copy the production configuration and set `gitea.url`, `gitea.instance_token_file`, `gitea.pages_url`, `gitea.data_namespace`, and `data.directory`. Use the Pages instance token issued by Gitea. Relative paths for the data directory, token file and error template resolve from the configuration file’s directory. [Configuration example](configs/gitea-pages.example.yaml)

```sh
cp configs/gitea-pages.example.yaml configs/gitea-pages.local.yaml
# Edit configs/gitea-pages.local.yaml before starting.
./gitea-pages -config configs/gitea-pages.local.yaml
```

If `gitea.pages_url` is `https://pages.example.net`, the `docs/site` repository is served at `https://docs.pages.example.net/site/` and `docs/.pages` at `https://docs.pages.example.net/`. Each custom domain authorized by Gitea serves its site at `/`.

Configure wildcard DNS for the Pages root and DNS for each custom domain. Terminate TLS at your reverse proxy, preserve the public Host, and list the proxy's IP ranges in `server.trusted_proxies` to trust its forwarded headers. The optional loopback management listener exposes `/live`, `/ready`, and `/status`.

A failed deployment keeps the last working release at addresses still authorized by Gitea. After an interrupted shutdown or an expired `gitea.offline_grace_period`, Pages syncs before restoring it.

### Storage and error pages

Each instance uses its own `data.directory`. Set `data.max_release_storage_bytes` to cap disk usage for installed releases and files used during installation. Set `server.static_cache` to tune the in-memory file cache or `server.error_page` to replace the built-in HTML template for Pages-generated errors.

| Script data | Default backend | Shared backend example |
| --- | --- | --- |
| `scripts.kv_url` | Local Badger | etcd |
| `scripts.storage_url` | Local files | S3 or MinIO |
| `scripts.events_url` | In-memory events | etcd |

Instances serving the same Gitea source can share script data by using matching `gitea.data_namespace` values and backend settings. Use separate etcd prefixes for KV and events. [Backend URL examples](configs/gitea-pages.example.yaml)

## Development

```sh
make fmt
make test lint check-examples
make check-types  # Requires Node.js and npm
make release
```

`make release` bundles both binaries, the configuration template, examples and TypeScript declarations in `dist/`.

## License

The project uses the Apache License 2.0. Code derived from Gitea is marked with its MIT license. [Apache License 2.0](LICENSE) · [MIT notice](LICENSES/MIT.txt)
