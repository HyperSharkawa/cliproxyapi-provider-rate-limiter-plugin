# CLIProxyAPI Provider Rate Limiter

English | [简体中文](README.zh-CN.md)

For CLIProxyAPI v8 hosts with credential-scoped interception (target v8.1.38). CPA selects credentials using its native weights, session affinity and priorities. The plugin checks the selected credential in `request.intercept_after` before execution. No CPA changes or extra headers are required.

## Configuration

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

Limit precedence is `auths.<auth_id>` > `providers.<provider>` > `default_rpm`. Each AuthID has its own sliding 60-second window shared across callers and models. A provider limit applies separately to each credential. Explicit `0` disables limiting. Negative limits are rejected. Configuration changes preserve recent admissions. Restarting the process or reloading the library resets them.

Each admission counts once, even if execution fails. Skipped credentials and retries internal to an admission incur no additional charge. The same rule applies to `count_tokens` and independent WebSocket turns that pass through credential admission.

When a credential is full, CPA can try another one within its authorization, pinning and retry rules. If RPM alone exhausts the pool, CPA returns HTTP 429 with `provider_rate_limit_exceeded` and `Retry-After` for the rejection surfaced by the host. A connection-bound WebSocket turn can receive an error frame and require a reconnect.

The plugin queries the host by auth index only when it needs to resolve a provider override. If that lookup cannot be verified, the credential is rejected with 503. Routes without auth selection are unmetered. CPA controls what happens when it skips the plugin, including after a circuit breaker trips. Windows are process-local.

## Management menu

The plugin registers a CPA management menu named **Provider Rate Limiter**. Open the sidebar menu, enter the CPA management key, and load the real accounts from `/v0/management/auth-files`. The page shows one editable RPM field per AuthID and a separate Provider-default table, so account IDs do not need to be copied into JSON by hand. Saving uses CPA's `/v0/management/plugins/provider-rate-limiter/config` endpoint and the plugin's runtime settings endpoint, so the values take effect immediately and survive a CPA restart.

## Build and test

Run from `go/` with a native C compiler. Use `.dll` for a Windows test build.

```bash
go test -race ./...
go vet ./...
go build -buildmode=c-shared -o ../build/provider-rate-limiter.so .
```

For Debian 11, build in a glibc 2.31 environment. Setting GOOS and GOARCH alone cannot enforce this. Use a clean Linux amd64 checkout with Go 1.26.10, GCC, libc6-dev, binutils, Git and Python 3.9+. Run the following from the repository root to verify the revision, tests, dependencies, exports, dynamic loading and GLIBC versions.

```bash
rev=$(git rev-parse HEAD)
bash scripts/build-linux.sh "$rev"
lib="$PWD/dist/linux-amd64/$rev/provider-rate-limiter.so"
bash scripts/smoke.sh /path/to/cpa "$lib"
```

The build preserves the library, build information and SHA256 manifest per commit. Move existing output aside before rebuilding the same commit. The smoke test uses `unshare -Urn`, `ip`, loopback only and temporary mock credentials. Add `--baseline /path/to/v0.4.2.so` for comparison or `--fork` to exercise the custom host's key scope, RPM and TPM rules.

Inside a container with only `lo`, run `python3 -I -B -u scripts/smoke.py /path/to/cpa "$lib"` with the same options. Add `--fork --usd` to verify USD charges and reservation release. Provide this mock price feed at `/var/lib/cpa-pricing/prices.json` only inside a disposable test container. Leave existing price files untouched.

```json
{"OpenRouter":{"updated":2000000000,"models":{"rpm-sample":{"input":1,"output":2}}}}
```

See `tests/host` for tests that load the same library in the official and custom hosts with an in-memory upstream. Keep a working backup outside the plugin discovery directory and load only one version at a time.

## Custom CPA plugin-store source

This repository includes `registry.json` for use as a third-party CPA plugin-store source. Add the raw URL below to the CPA configuration under `plugins.store-sources`:

```yaml
plugins:
  store-sources:
    - https://raw.githubusercontent.com/lsmallice/cliproxyapi-provider-rate-limiter-plugin/main/registry.json
```
