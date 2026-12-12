# Gitea Pages v2

[English](README.md)

用于发布静态网站和 JavaScript HTTP 服务的自托管工具。Gitea Pages 从 Gitea 拉取带版本的站点制品，并回报每个默认域名或自定义域名当前服务的版本。生产服务需要支持 Pages 同步协议的 Gitea 实例。[Gitea PR #40071](https://github.com/go-gitea/gitea/pull/40071)

## 功能

- 静态站点支持目录首页、自定义 404、SPA 回退和有容量限制的内存缓存。
- Goja 服务支持异步 HTTP 处理、流式响应、SSE 和 WebSocket。
- 自动同步并在本地发布站点制品，可配置磁盘占用上限。
- 本地预览监听文件变化并重新加载，可独立于 Gitea 运行。

## 快速开始

解压发布包后，运行内置示例。使用源码时，先在仓库根目录用 Go 1.27 或更高版本执行 `make pages-preview gitea-pages`。

```sh
./pages-preview -dir examples/js/hello-world -watch
```

打开 [localhost:8080](http://localhost:8080/) 或 Codespace 的 8080 端口转发地址。`/` 提供静态首页，`/hello` 由 Goja 处理。预览接受任意 Host，允许脚本访问本机和私网，适合在受信任的开发环境中使用。[预览参数与示例](examples/README.md)

## 站点配置

纯静态站点可以直接放置 `index.html`。要同时运行脚本，将公开文件放在 `public/`，在站点根目录创建 `.pages.yaml`。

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

在 `app/index.js` 注册处理器。访问 `/api/hello` 会返回 `{"path":"/hello"}`。

```js
serve(request => http.json({ path: request.routePath }));
```

路由按完整路径段匹配，最长路径优先。脚本入口应放在静态目录之外。Goja 默认按需启动，空闲达到 `scripts.idle_timeout` 后回收。[站点配置说明](examples/README.md#site-configuration) · [Goja 服务](examples/js/README.md) · [TypeScript 声明](typescript/globals.d.ts)

## 部署

复制生产配置并填写 `gitea.url`、`gitea.instance_token_file`、`gitea.pages_url`、`gitea.data_namespace` 和 `data.directory`。令牌文件应包含 Gitea 签发的 Pages 实例令牌。数据目录、令牌文件和错误模板的相对路径均以配置文件所在目录为基准。[配置示例](configs/gitea-pages.example.yaml)

```sh
cp configs/gitea-pages.example.yaml configs/gitea-pages.local.yaml
# 启动前编辑 configs/gitea-pages.local.yaml。
./gitea-pages -config configs/gitea-pages.local.yaml
```

如果 `gitea.pages_url` 是 `https://pages.example.net`，`docs/site` 仓库的访问地址为 `https://docs.pages.example.net/site/`，`docs/.pages` 的访问地址为 `https://docs.pages.example.net/`。Gitea 授权的自定义域名从 `/` 提供站点。

为 Pages 根域名配置通配 DNS，并为每个自定义域名配置 DNS。由反向代理处理 TLS，保留公网 Host，并在 `server.trusted_proxies` 中填写代理的 IP 或网段以采信转发报头。可选的回环管理端口提供 `/live`、`/ready` 和 `/status`。

新制品校验失败时，仍获授权的地址继续提供上次可用版本。异常退出或超过 `gitea.offline_grace_period` 后，Pages 会先同步再恢复该版本。

### 存储与错误页

每个实例使用自己的 `data.directory`。通过 `data.max_release_storage_bytes` 限制已安装制品和安装临时文件的磁盘占用。通过 `server.static_cache` 调整内存文件缓存。设置 `server.error_page` 可替换 Pages 生成错误时使用的内置 HTML 模板。

| 脚本数据 | 默认后端 | 共享后端示例 |
| --- | --- | --- |
| `scripts.kv_url` | 本地 Badger | etcd |
| `scripts.storage_url` | 本地文件 | S3 或 MinIO |
| `scripts.events_url` | 内存事件 | etcd |

同一个 Gitea 来源的实例可使用相同的 `gitea.data_namespace` 和后端配置来共享脚本数据。etcd 的 KV 和事件各用独立前缀。[后端 URL 示例](configs/gitea-pages.example.yaml)

## 开发

```sh
make fmt
make test lint check-examples
make check-types  # 需要 Node.js 和 npm
make release
```

`make release` 将两个可执行文件、配置模板、示例和 TypeScript 声明打包到 `dist/`。

## 许可证

项目采用 Apache License 2.0。源自 Gitea 的代码标注了其 MIT 许可证。[Apache License 2.0](LICENSE) · [MIT 许可声明](LICENSES/MIT.txt)
