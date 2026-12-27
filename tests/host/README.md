# In-process CPA integration tests

Build the plugin for the current OS and set `CPA_PLUGIN` to its absolute path.
The default is `../../build/provider-rate-limiter` plus the system's shared
library suffix. The tests check the SHA256 of the loaded artifact.

Run from `tests/host` with a local checkout of CPA v8. The test-only module
uses CPA's internal loader and registry. The plugin itself needs neither.
One local Go workspace per host keeps the two versions separate. For example,
in PowerShell with the repositories side by side:

```powershell
# Run these two lines once to create local, ignored workspace files.
"go 1.26.10`nuse (`n .`n ../../../CLIProxyAPI-official`n)" | Set-Content -Encoding ascii official.work
"go 1.26.10`nuse (`n .`n ../../../CLIProxyAPI`n)" | Set-Content -Encoding ascii fork.work

$env:GOWORK = Join-Path $PWD 'official.work'
go test -count=1 -v .
$env:GOWORK = Join-Path $PWD 'fork.work'
go test -tags keyscope -count=1 -v .
Remove-Item Env:GOWORK
```

For a single checkout, use `go work init . /path/to/CLIProxyAPI` once and
then `go test -count=1 -v .`. Add `-tags keyscope` only for the fork that
provides `internal/keyscope`.

The tests exercise CPA's request handlers, credential manager, native weighted
selector, session affinity, plugin RPC and management routes. An in-memory
executor records credential IDs. The fork tests inject the same account scope
rules as its middleware. HTTP authentication, ingress billing, real provider
transports and Linux ABI compatibility require separate checks.
