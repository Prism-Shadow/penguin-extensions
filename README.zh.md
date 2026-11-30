# PenguinHarness 插件索引

[English](README.md)

[PenguinHarness][harness] 官方插件目录、校验工具链与内容寻址 Blob 加速服务。插件作者通过
Pull Request 在 `index/` 下提交清单条目；CI 完成校验后构建静态索引产物，由
`plugins.penguin.ooo`、GitHub Releases 与 GitHub Pages 分发镜像。

## 公开端点

| 入口                             | 地址                                                                                           | 用途                                                                                        |
| -------------------------------- | ---------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------- |
| **概览首页**                     | <https://plugins.penguin.ooo/>                                                                 | 线上客观数据视图（`/index/v1/index.json` 体积、条目数、各包 `.tgz` 大小、占比与更新时间）。 |
| **规范索引（`v1`）**             | <https://plugins.penguin.ooo/index/v1/index.json>                                              | 生产插件索引（`v1`，当前默认版本）。                                                        |
| **展示资产**                     | `https://plugins.penguin.ooo/assets/<name>/<version>/{icon.svg,README.md}`                     | 仅从通过 SHA-512 校验的 tarball 中提取的 `icon.svg` 与 `README.md`。                        |
| **Blob 服务（`v1`）**            | `https://plugins.penguin.ooo/blob/v1/sha512:<safeBase64>`                                      | 单一规范内容寻址包体端点（支持 HTTP `Range`，不设 `.tgz` 后缀别名以防 CDN 缓存分裂）。      |
| **健康检查**                     | <https://plugins.penguin.ooo/healthz>                                                          | 服务健康状态、索引新鲜度与热缓存遥测（就绪探针见 `/readyz`）。                              |
| **GitHub Pages（纯静态 `v1`）**  | <https://prism-shadow.github.io/penguin-harness-plugins/index/v1/index.json>                   | 纯静态 `v1` 镜像，直接验证零后端自托管可行性。                                              |
| **GitHub Releases（`nightly`）** | <https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json> | 定时刷新的权威 Release 资产索引。                                                           |

> **协议状态：** 当前生产环境统一使用 `v1`（`/index/v1/index.json`）。`plugins.penguin.ooo` 上已挂出的
> `v2` 稀疏端点（`/index/v2/catalog.json`、`/index/v2/pkg/<name>.json`、`/index/v2/meta/<name>.json`）
> 仅作为原型实现，尚未作为客户端默认协议启用（设计草案见 [PenguinHarness][harness] 的 `PRFC-0006`）。

## 架构与信任模型

本仓库是**可验证的插件目录（Catalogue）**，而非源码托管源。插件 Tarball 本体留在上游分发渠道
（**GitHub Releases** 和/或 **npm**）；本仓库中的每条记录仅保存不可变元信息、内容哈希与经 CI 核验的渠道地址：

1. **单一完整性锚点（`dist.integrity`）**：每条发布均钉死对 `.tgz` 精确字节计算的 SRI `sha512-<base64>` 摘要；客户端与加速镜像对任何哈希不匹配的包一律拒收。
2. **校验阶段零代码执行**：CI 安装依赖时全程禁用生命周期脚本，仅静态读取文件，绝不导入或执行提交的插件代码。
3. **仅限白名单的 Blob 分发**：`cmd/registry` 基于同一份原子索引快照校验每一次 `/blob/*` 请求（未收录或已撤回条目返回 `403`，索引超期返回 `503`），冷流转发边流式校验 SHA-512，校验通过才发送最后一个字节。
4. **不可变条目路径**：`index/` 下已收录的条目路径永不移动或原地篡改；需要下架或替换时仅标记 `yanked`。
5. **纯静态托管兼容**：`/index/v1/index.json` 直接发布到 GitHub Pages，证明任意静态文件服务（GitHub Pages、S3/R2、Nginx）无需后端代码即可自托管 PenguinHarness 索引。

## 仓库目录结构

```text
index/<entry>/manifest.toml          插件发布清单（元信息、分发渠道、维护者）
index/<entry>/package-lock.json      使用 npm 渠道时的锁定文件
packages/penguin-plugin-index/       pnpm workspace 包：校验器、资产收集器与索引构建器
plugin-index/                        共享条目格式与解析库（@prismshadow/penguin-plugin-index）
cmd/registry/                        Go 索引镜像、Blob 加速服务与 Dockerfile
internal/registry/                   服务端路由、SQLite 状态库、热缓存分片与后台同步器
skills/penguin-plugin-index/         供 Harness 会话使用的交互式提交 Skill
docs/                                提交流程规范、清单格式、分类与许可证要求
```

`<entry>` 的路径格式为 `[<@scope>/]<bucket>/<name>/<version>`（当同一版本存在多份内容时为
`[<@scope>/]<bucket>/<name>/<version>/<key>`，其中 `<key>` 是 SHA-512 摘要的 base64url 编码）。
两级 `<bucket>` 沿用 crates.io 前缀分桶规则（1–2 字符名用 `1` 或 `2`，3 字符名用 `3/<c1>`，其余用
`<c1c2>/<c3c4>`），避免单目录文件过多。例如 `@penguinharness/sandbox-bwrap` `0.2.2` 位于
`index/@penguinharness/sa/nd/sandbox-bwrap/0.2.2/`。

> **迁移说明：** 既有条目已从 `packages/<entry>/` 迁移至 `index/<entry>/`。
> **所有新提交的 PR 必须写入 `index/<entry>/`。** 为兼容尚未合入的在途 PR，CI 暂时同时接受旧路径
> `packages/<entry>/`。

## 提交插件

完整规则请参阅 [CONTRIBUTING.md](CONTRIBUTING.md) 与 [docs/manifest.md](docs/manifest.md)，也可以在
Harness 会话中直接使用内置提交 Skill（[docs/submitting-with-a-skill.md](docs/submitting-with-a-skill.md)）。

1. **发布插件包**：将 ESM 插件 Tarball（或声明 `ifaces.json` 的纯资源 Skill / Workbench 包）以
   [允许的许可证](docs/licensing.md) 发布至 **npm** 和/或不可变 HTTPS 渠道（如 **GitHub Releases**）。
2. **在 `index/` 下新增条目**：
   - npm 渠道：执行 `pnpm new-entry <name>@<version>` 自动生成 `index/<entry>/manifest.toml`、`package-lock.json` 与 `integrity`。
   - HTTPS / GitHub Releases 渠道：按 [docs/manifest.md](docs/manifest.md) 直接编写 `index/<entry>/manifest.toml`。
   - 补全 `categories`（[docs/categories.md](docs/categories.md)）与 `owners`。
3. **提交 Pull Request**：CI 会自动校验 schema、路径不可变性、上游 Tarball 哈希以及所有受支持版本 PenguinHarness 索引读取器的兼容性。

## 消费索引

`v1` 索引（`/index/v1/index.json`）是一个扁平的发布条目 JSON 数组：

```json
[
  {
    "name": "@acme/widgets",
    "version": "1.2.3",
    "description": "Widget tools for PenguinHarness.",
    "authors": ["Ada <https://github.com/ada>"],
    "license": "MIT",
    "repository": "https://github.com/acme/widgets",
    "keywords": ["widgets", "linux"],
    "categories": ["software-development"],
    "integrity": "sha512-O7Eu2jwpjbXeJVl/VNkk8uF+eKJq2JU+2CGO5oLwu76QIeLzAJ0VLJEb8fJexoOpAnFBZnZ6+9jlvQ+wEk7Lig==",
    "channels": [
      {
        "kind": "github",
        "url": "https://github.com/acme/widgets/releases/download/v1.2.3/widgets-1.2.3.tgz"
      },
      { "kind": "npm", "url": "https://registry.npmjs.org/@acme/widgets/-/widgets-1.2.3.tgz" }
    ],
    "updatedAt": 1755000000
  }
]
```

客户端建议：

- 请求时携带 `Accept-Encoding: zstd, gzip` 与 `If-None-Match`（`ETag`）条件缓存头。
- 忽略未知的可选字段（新增可选字段始终保持向后兼容）。
- 解压前必须对下载的 Tarball 字节校验 `integrity`（SHA-512），不一致则拒绝安装。

## 自托管镜像服务

开箱支持两种自托管形态：

- **纯静态镜像（仅索引）**：执行 `pnpm build`，将 `dist/` 部署到任意静态托管（GitHub Pages、Nginx、Cloudflare Pages、S3/R2），零后端计算即可提供 `/index/v1/index.json`。
- **完整加速节点（`cmd/registry`）**：Go 服务提供原子快照分发、二级十六进制分片 SSD 热缓存、O(1) 内存 SHA-512 校验冷流、自适应带宽让路与 SQLite 状态持久化；配置项见 [cmd/registry/README.md](cmd/registry/README.md)。

```bash
go test -race ./...
docker build -f cmd/registry/Dockerfile -t penguin-registry:latest .
```

## 开发命令

### 索引与校验（Node / pnpm）

| 命令                              | 说明                                                                                                 |
| --------------------------------- | ---------------------------------------------------------------------------------------------------- |
| `pnpm new-entry <name>@<version>` | 从已发布的 npm 包生成 `index/<entry>/manifest.toml`、lock 文件与 `integrity`。                       |
| `pnpm validate`                   | 离线校验 `index/`（及兼容期 `packages/`）下的 schema、路径、所有权与不可变规则。                     |
| `pnpm check-npm`                  | 在线校验上游 npm / HTTPS 渠道、Tarball 哈希与归档内容（`--all` 为全量扫描）。                        |
| `pnpm build`                      | 构建 `dist/index/v1/index.json`、`dist/index.json` 与 `dist/assets/`。                               |
| `pnpm check-harness`              | 用全部受支持版本的 PenguinHarness 索引读取器校验构建产物（设置 `HARNESS_MAIN_READER` 时含 `main`）。 |
| `pnpm test`                       | 运行 `packages/penguin-plugin-index` 与 `plugin-index` 单元测试。                                    |

### 注册表与 Blob 服务（Go）

| 命令                                        | 说明                                                                 |
| ------------------------------------------- | -------------------------------------------------------------------- |
| `go vet ./...`                              | 静态检查 `cmd/registry` 与 `internal/registry`。                     |
| `go test -race ./...`                       | 带竞态检测运行 Go 单元测试。                                         |
| `docker build -f cmd/registry/Dockerfile .` | 构建非 root（`10001:10001`）、动态链接系统 `libsqlite3` 的容器镜像。 |

## 许可证

本仓库内的工具链与服务端代码采用 [Apache-2.0](LICENSE) 许可证；收录的各个插件沿用其各自清单中声明的许可证。

[harness]: https://github.com/Prism-Shadow/penguin-harness
