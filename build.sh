#!/usr/bin/env bash
# 编译全部客户端，并把它们内嵌进一个 linux/amd64 服务端。结果在 dist/。
# 用法：./build.sh            VERSION=1.2.3 ./build.sh
set -euo pipefail
cd "$(dirname "$0")"
VERSION=${VERSION:-0.2.4}
GO_VERSION=1.27.5
sha256() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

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
  got=$(sha256 ".toolchain/$f" | cut -d' ' -f1)
  [ "$want" = "$got" ] || { echo "Go 安装包校验失败" >&2; exit 1; }
  tar -xzf ".toolchain/$f" -C .toolchain && rm ".toolchain/$f"
fi
if [ -x .toolchain/go/bin/go ]; then . ./env.sh; fi

export CGO_ENABLED=0
out=internal/server/clients
mkdir -p dist "$out"

# 不写入 git 信息：同样的源码总是得到同样的文件，客户端据此判断有没有更新。
build() { # 系统 架构 文件名 程序 版本 [附加链接参数]
  GOOS=$1 GOARCH=$2 go build -trimpath -buildvcs=false -ldflags "-s -w -X agy-meter/internal/api.Version=$5 ${6:-}" -o "dist/$3" "./cmd/$4"
}
clients() { # 版本
  echo "客户端 $1"
  for os in linux darwin windows; do
    for arch in amd64 arm64; do
      if [ $os = windows ]; then
        build $os $arch "agy-meter-$os-$arch.exe" agy-meter "$1"
        build $os $arch "agy-meter-$os-$arch-w.exe" agy-meter "$1" -H=windowsgui
      else
        build $os $arch "agy-meter-$os-$arch" agy-meter "$1"
      fi
    done
  done
}
sums() { (cd dist && sha256 $1 | LC_ALL=C sort -k2); } # 符合通配符的文件

# clients.sum 记录最近一次有变化的客户端。编译结果和它相同，就沿用那个版本号，设备不会被提示更新，
# 发布时也只放服务端；不同就使用新的版本号。
rm -f dist/clients.sum
CLIENT=$(sed -n '1s/^# //p' clients.sum)
clients "$CLIENT"
if [ "$(sums 'agy-meter-*-*')" != "$(sed 1d clients.sum)" ]; then
  CLIENT=$VERSION
  clients "$CLIENT"
  (echo "# $CLIENT" && sums 'agy-meter-*-*') > dist/clients.sum
  echo "客户端和 clients.sum 记录的不同。发布时请用 dist/clients.sum 替换它。"
fi
rm -f "$out"/*.gz
for f in dist/agy-meter-*-*; do gzip -9nc "$f" > "$out/$(basename "$f").gz"; done

echo "服务端 $VERSION"
build linux amd64 agy-meter-server agy-meter-server "$VERSION" "-X agy-meter/internal/server.clientVersion=$CLIENT"
# 发布的就是 SHA256SUMS 里列出的文件。
if [ "$CLIENT" = "$VERSION" ]; then sums 'agy-meter-*'; else sums agy-meter-server; fi > dist/SHA256SUMS
ls -lh dist | awk 'NR>1{print "  " $5 "\t" $9}'
