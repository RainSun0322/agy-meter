#!/bin/sh
# 安装 agy-meter 客户端 {{.Version}}，上报到 {{.Server}}
# 用法：curl -fsSL {{.Server}}/install.sh | sh -s -- --token <部署码> [--name <设备名>]
set -eu

server='{{.Server}}'
token=''
name=''
while [ $# -gt 0 ]; do
  case "$1" in
    --token) token=${2:-}; shift 2 ;;
    --name) name=${2:-}; shift 2 ;;
    --server) server=${2:-}; shift 2 ;;
    *) echo "未知参数：$1" >&2; exit 2 ;;
  esac
done

die() { echo "错误：$*" >&2; exit 1; }

# Everything runs inside main, so a download that breaks off half way does nothing.
main() {
  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "不支持的系统：$(uname -s)" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) die "不支持的架构：$(uname -m)。agy 只提供 64 位版本" ;;
  esac
  if [ "$os" = linux ]; then
    if [ "$(uname -o 2>/dev/null || true)" = Android ]; then die "不支持 Android"; fi
    if ldd --version 2>&1 | grep -qi musl; then die "agy 不支持 Alpine 等使用 musl 的系统"; fi
  fi

  case "$os-$arch" in
{{- range $target, $file := .Files}}
    {{$target}}) sum={{$file.SHA256}} ;;
{{- end}}
    *) die "服务端没有 $os-$arch 的客户端" ;;
  esac

  dir="$HOME/.agy-meter/bin"
  mkdir -p "$dir"
  tmp=$(mktemp "$dir/.download-XXXXXX")
  trap 'rm -f "$tmp"' EXIT
  url="$server/dl/agy-meter-$os-$arch"
  echo "正在下载 $url"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL -o "$tmp" "$url" || die "下载失败"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$tmp" "$url" || die "下载失败"
  else
    die "需要 curl 或 wget"
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    got=$(sha256sum "$tmp" | cut -d' ' -f1)
  else
    got=$(shasum -a 256 "$tmp" | cut -d' ' -f1)
  fi
  [ "$got" = "$sum" ] || die "文件校验失败，没有安装"
  chmod 755 "$tmp"
  set -- setup --server "$server" --token "$token"{{if .AllowHTTP}} --allow-http{{end}}
  if [ -n "$name" ]; then set -- "$@" --name "$name"; fi
  "$tmp" "$@"
}

main
