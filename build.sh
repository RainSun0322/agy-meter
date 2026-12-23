#!/usr/bin/env bash
# 编译全部客户端，并把它们内嵌进一个 linux/amd64 服务端。结果在 dist/。
# 用法：./build.sh            VERSION=1.2.3 ./build.sh
set -euo pipefail
cd "$(dirname "$0")"
VERSION=${VERSION:-0.2.1}
GO_VERSION=1.27.5

# 没有合适的 Go 时，下载一份到 .toolchain，不影响系统。
if [ ! -x .toolchain/go/bin/go ] && ! go version 2>/dev/null | grep -qE 'go1\.(2[7-9]|[3-9][0-9])'; then
  case "$(uname -s)-$(uname -m)" in
    Linux-x86_64) f=go$GO_VERSION.linux-amd64.tar.gz ;;
    Linux-aarch64) f=go$GO_VERSION.linux-arm64.tar.gz ;;
    Darwin-arm64) f=go$GO_VERSION.darwin-arm64.tar.gz ;;
    Darwin-x86_64) f=go$GO_VERSION.darwin-amd64.tar.gz ;;
    *) echo "请先安装 Go $GO_VERSION 或更新版本" >&2; exit 1 ;;
  esac
  mkdir -p .toolchain
  echo "正在下载 $f"
  curl -fsSL -o ".toolchain/$f" "https://go.dev/dl/$f"
  want=$(curl -fsSL "https://dl.google.com/go/$f.sha256")
  got=$( (sha256sum ".toolchain/$f" 2>/dev/null || shasum -a 256 ".toolchain/$f") | cut -d' ' -f1)
  [ "$want" = "$got" ] || { echo "Go 安装包校验失败" >&2; exit 1; }
  tar -xzf ".toolchain/$f" -C .toolchain && rm ".toolchain/$f"
fi
if [ -x .toolchain/go/bin/go ]; then . ./env.sh; fi

export CGO_ENABLED=0
flags="-s -w -X agy-meter/internal/api.Version=$VERSION"
# 不写入 git 信息：同样的源码总是得到同样的文件，客户端据此判断有没有更新。
out=internal/server/clients
mkdir -p dist "$out"
rm -f "$out"/*.gz

client() { # 系统 架构 名称 附加链接参数
  GOOS=$1 GOARCH=$2 go build -trimpath -buildvcs=false -ldflags "$flags ${4:-}" -o "dist/$3" ./cmd/agy-meter
  gzip -9nc "dist/$3" > "$out/$3.gz"
  echo "  $3"
}
echo "客户端 $VERSION"
for os in linux darwin windows; do
  for arch in amd64 arm64; do
    if [ $os = windows ]; then
      client $os $arch "agy-meter-$os-$arch.exe"
      client $os $arch "agy-meter-$os-$arch-w.exe" -H=windowsgui
    else
      client $os $arch "agy-meter-$os-$arch"
    fi
  done
done
echo "服务端 $VERSION"
GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "$flags" -o dist/agy-meter-server ./cmd/agy-meter-server
(cd dist && LC_ALL=C sha256sum agy-meter-* | LC_ALL=C sort -k2 > SHA256SUMS)
ls -lh dist | awk 'NR>1{print "  " $5 "\t" $9}'
