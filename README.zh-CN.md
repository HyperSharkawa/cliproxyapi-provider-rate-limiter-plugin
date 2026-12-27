# CLIProxyAPI Provider Rate Limiter

[English](README.md) | 简体中文

适用于支持凭据级拦截的 CLIProxyAPI v8，开发基线为 v8.1.38。CPA 按原生权重、会话和优先级选号。插件通过 `request.intercept_after` 在转发前检查所选账号，无需修改 CPA 或添加请求头。

## 配置

```yaml
plugins:
  enabled: true
  configs:
    provider-rate-limiter:
      enabled: true
      priority: 100
      default_rpm: 60
      providers:
        codex: 60
        anthropic: 30
      auths:
        codex-account-01: 120
        codex-account-02: 90
```

限制优先级为：

```text
auths.<auth_id> > providers.<provider> > default_rpm
```

每个 AuthID 拥有独立的 60 秒滑动窗口。同一账号跨入口 Key 和模型共用额度。Provider 限额分别应用到每个账号。显式 `0` 表示不限流，负数会使配置被拒绝。热更新保留已有窗口，重启进程或重新加载动态库会重置窗口。

一次凭据准入计一次，后续执行失败仍计数。被拒绝的账号不扣额度。同一次准入内的内部重发不另计。经过凭据准入的 `count_tokens` 和独立的 WebSocket 推理轮次沿用同一规则。

额度用尽时，插件只拒绝当前凭据。CPA 在权限、固定会话和重选次数允许的范围内换号。所有可用账号均因限流被拒绝时返回 HTTP 429、`provider_rate_limit_exceeded` 和 `Retry-After`。该时间对应宿主返回的那次拒绝。绑定连接的 WebSocket 续轮可能收到错误帧，需要重连。

仅在需要 Provider 覆盖时按账号索引查询宿主运行时信息。若无法核实所选账号的 Provider，返回凭据级 503。没有经过账号选择的直连路由不计数。CPA 未调用插件时（如插件熔断）沿用宿主行为。多个进程之间不共享窗口。

## 管理菜单

插件会向 CPA 注册 **Provider Rate Limiter** 管理菜单。请打开侧边栏菜单并输入 CPA 管理密钥，页面会从 `/v0/management/auth-files` 读取真实账号列表，按 AuthID 为每个账号提供独立的 RPM 输入框，同时提供按 Provider 设置默认限制的表格，不再需要手工填写 `auths` JSON。保存时会同时调用 CPA 的 `/v0/management/plugins/provider-rate-limiter/config` 配置接口和插件运行时设置接口，因此修改立即生效，重启 CPA 后也会保留。

## 构建和验证

在插件仓库的 `go/` 目录执行以下命令。使用支持 CGO 的本机编译器，Windows 将扩展名改成 `.dll`。

```bash
go test -race ./...
go vet ./...
go build -buildmode=c-shared -o ../build/provider-rate-limiter.so .
```

在 Debian 11 上部署时，应使用 glibc 2.31 环境构建。仅设置 GOOS 和 GOARCH 无法限制 GLIBC 依赖。准备干净的 Linux amd64 检出、Go 1.26.10、GCC、libc6-dev、binutils、Git 和 Python 3.9+。从仓库根目录执行以下命令，构建脚本会核对指定提交、单测、模块依赖、导出符号、动态加载和 GLIBC 版本。

```bash
rev=$(git rev-parse HEAD)
bash scripts/build-linux.sh "$rev"
lib="$PWD/dist/linux-amd64/$rev/provider-rate-limiter.so"
bash scripts/smoke.sh /path/to/cpa "$lib"
```

每个提交的库、构建信息和 SHA256 清单保存在独立目录。重复构建前请自行保留已有产物。冒烟测试要求系统支持 `unshare -Urn` 和 `ip`，仅使用回环网络和临时模拟配置。可加 `--baseline /path/to/v0.4.2.so` 对比原版，二开版另加 `--fork` 验证入口权限、RPM 和 TPM。

在已隔离且只有 `lo` 的容器内，可直接执行 `python3 -I -B -u scripts/smoke.py /path/to/cpa "$lib"`，参数相同。二开版的 `--fork --usd` 还会核验美元扣费与预留释放。请仅在一次性测试容器内为 `/var/lib/cpa-pricing/prices.json` 准备以下模拟价格。不要覆盖已有价格文件。

```json
{"OpenRouter":{"updated":2000000000,"models":{"rpm-sample":{"input":1,"output":2}}}}
```

不启动 HTTP 服务的宿主测试见 `tests/host`。使用同一动态库分别加载官方和二开宿主，验证本地插件接口、账号调度与限流。升级时保留可用旧库，避免同时加载两个版本。

## 自定义 CPA 插件商店源

仓库包含可直接作为第三方 CPA 插件商店源使用的 `registry.json`。在 CPA 配置的 `plugins.store-sources` 下添加：

```yaml
plugins:
  store-sources:
    - https://raw.githubusercontent.com/lsmallice/cliproxyapi-provider-rate-limiter-plugin/main/registry.json
```
