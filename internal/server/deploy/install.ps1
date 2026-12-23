# 安装 agy-meter 客户端 {{.Version}}，上报到 {{.Server}}
# 用法：$env:AGY_METER_TOKEN='<部署码>'; irm {{.Server}}/install.ps1 | iex
& {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue'
  $server = '{{.Server}}'
  $sums = @{
{{- range $target, $file := .Files}}
    '{{$target}}' = '{{$file.SHA256}}'
{{- end}}
  }
  if (-not [Environment]::Is64BitOperatingSystem) { throw 'agy 只提供 64 位版本，不支持 32 位 Windows' }
  $arch = 'amd64'
  if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64' -or $env:PROCESSOR_ARCHITEW6432 -eq 'ARM64') { $arch = 'arm64' }
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
  $tmp = Join-Path ([IO.Path]::GetTempPath()) ('agy-meter-' + [Guid]::NewGuid().ToString('N'))
  New-Item -ItemType Directory -Path $tmp | Out-Null
  try {
    # The second program has no console window and is used in the background.
    foreach ($f in @(@{ target = "windows-$arch"; file = 'agy-meter.exe' }, @{ target = "windows-$arch-w"; file = 'agy-meterw.exe' })) {
      $want = $sums[$f.target]
      if (-not $want) { throw "服务端没有 $($f.target) 的客户端" }
      $url = "$server/dl/agy-meter-$($f.target).exe"
      $path = Join-Path $tmp $f.file
      Write-Host "正在下载 $url"
      Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $path
      if ((Get-FileHash -Algorithm SHA256 $path).Hash -ne $want) { throw '文件校验失败，没有安装' }
    }
    $a = @('setup', '--server', $server, '--token', "$env:AGY_METER_TOKEN"{{if .AllowHTTP}}, '--allow-http'{{end}})
    if ($env:AGY_METER_NAME) { $a += @('--name', $env:AGY_METER_NAME) }
    & (Join-Path $tmp 'agy-meter.exe') @a
    if ($LASTEXITCODE -ne 0) { throw '安装没有完成' }
  } finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    Remove-Item Env:AGY_METER_TOKEN -ErrorAction SilentlyContinue
  }
}
