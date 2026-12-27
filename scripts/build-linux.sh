#!/usr/bin/env bash
# Run in a clean Linux amd64 checkout with glibc 2.31 and Go 1.26.10.
set -euo pipefail
umask 022
export LC_ALL=C
root=$(cd -- "$(dirname -- "$0")/.." && pwd -P)
cd "$root"
fail() { echo "build-linux: $*" >&2; exit 1; }
[[ $# == 1 && $1 =~ ^[0-9a-f]{40}$ ]] || fail "usage: bash scripts/build-linux.sh FULL_COMMIT_SHA"
rev=$1
check_source() {
    local status
    [[ $(git rev-parse HEAD) == "$rev" ]] || fail "expected HEAD at $rev"
    status=$(git status --porcelain)
    [[ -z $status ]] || fail "expected a clean checkout"
}
check_source

export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=-mod=readonly
export GOOS=linux GOARCH=amd64 GOAMD64=v1 CGO_ENABLED=1 CC=gcc
export GOMAXPROCS=1 GOMEMLIMIT=240MiB GOTELEMETRY=off
unset CGO_CFLAGS CGO_CPPFLAGS CGO_CXXFLAGS CGO_LDFLAGS GOEXPERIMENT
[[ $(uname -sm) == "Linux x86_64" ]] || fail "requires Linux x86_64"
[[ $(getconf GNU_LIBC_VERSION) == "glibc 2.31" ]] || fail "requires glibc 2.31"
[[ $(gcc -dumpmachine) == "x86_64-linux-gnu" ]] || fail "requires native amd64 GCC"
[[ $(go version) == "go version go1.26.10 linux/amd64" ]] || fail "requires Go 1.26.10"

base="$root/dist/linux-amd64"
out="$base/$rev"
[[ ! -e $out && ! -L $out ]] || fail "preserving existing output $out"
export GOCACHE="$base/cache/go-build" GOMODCACHE="$base/cache/mod" TMPDIR="$base/cache/tmp"
mkdir -p "$GOCACHE" "$GOMODCACHE" "$TMPDIR"
stage=$(mktemp -d "$base/.build-XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
so=provider-rate-limiter.so
cd "$root/go"
go test -p 1 -count=1 ./...
go mod verify
go build -p 1 -buildvcs=true -buildmode=c-shared -trimpath -ldflags='-s -w' -o "$stage/$so" .
check_source

cd "$stage"
go version -m "$so" | tee build-info.txt
grep -Fq "vcs.revision=$rev" build-info.txt || fail "missing expected source revision"
grep -Fq 'vcs.modified=false' build-info.txt || fail "unverified source state"
python3 -I - "$so" <<'PY'
import ctypes, os, re, subprocess, sys

path = os.path.abspath(sys.argv[1])
def readelf(flag):
    return subprocess.check_output(["readelf", "--wide", flag, path], text=True)

header = readelf("--file-header")
for field, value in [("Class", "ELF64"), ("Machine", "Advanced Micro Devices X86-64"), ("Type", "DYN")]:
    if not re.search(rf"{field}:\s+{value}\b", header):
        sys.exit(f"unexpected ELF {field}")
dynamic = readelf("--dynamic")
if "(RPATH)" in dynamic or "(RUNPATH)" in dynamic:
    sys.exit("unexpected ELF search path")
print("Dependencies:", re.findall(r"\(NEEDED\).*?\[(.*?)\]", dynamic))
names = set(re.findall(r"Name:\s+GLIBC_(\S+)", readelf("--version-info")))
if not names or any(not re.fullmatch(r"\d+(?:\.\d+)+", n) for n in names):
    sys.exit(f"unexpected glibc symbol versions: {names}")
highest = max(tuple(map(int, n.split("."))) for n in names)
if highest > (2, 31):
    sys.exit(f"incompatible glibc symbol versions: {names}")
print("Highest required glibc:", ".".join(map(str, highest)))
exports = readelf("--dyn-syms").splitlines()
plugin = ctypes.CDLL(path, mode=os.RTLD_NOW)
for name in ("cliproxy_plugin_init", "cliproxyPluginCall", "cliproxyPluginFree", "cliproxyPluginShutdown"):
    if not any("GLOBAL" in line and "UND" not in line and line.endswith(" " + name) for line in exports):
        sys.exit(f"missing export: {name}")
    getattr(plugin, name)
print("Dynamic load and plugin exports OK")
PY
sha256sum "$so" | tee SHA256SUMS
sha256sum -c SHA256SUMS
cd "$base"
mv -T "$stage" "$out"
trap - EXIT
echo "$out/$so"
