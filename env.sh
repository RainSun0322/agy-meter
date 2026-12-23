# Source this to use the project-local Go toolchain: . ./env.sh
_root=$(cd "$(dirname "${BASH_SOURCE:-$0}")" && pwd)
export GOROOT="$_root/.toolchain/go" GOPATH="$_root/.toolchain/gopath" GOCACHE="$_root/.toolchain/gocache" GOTMPDIR="$_root/.toolchain/tmp"
export GOTOOLCHAIN=local CGO_ENABLED=0 GOFLAGS=-modcacherw PATH="$_root/.toolchain/go/bin:$PATH"
mkdir -p "$GOTMPDIR"
