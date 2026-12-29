# Embedded in the Windows binary. Only fixed operations and two SHA-256
# content digests identify the allowed change. The write lease is a kernel
# object name only. No profile or caller-supplied path.
$ErrorActionPreference = 'Stop'
$PSModuleAutoLoadingPreference = 'None'
$path = [IO.Path]::Combine([Environment]::SystemDirectory, 'drivers\etc\hosts')
function Check-Location {
    for ($p = $path; $p; $p = [IO.Path]::GetDirectoryName($p)) {
        if ([IO.File]::GetAttributes($p) -band [IO.FileAttributes]::ReparsePoint) { throw 'link' }
    }
    if ([IO.FileInfo]::new($path).Length -gt 1048576) { throw 'size' }
}
function Digest([byte[]]$bytes) {
    $sha = [Security.Cryptography.SHA256]::Create()
    try { return [BitConverter]::ToString($sha.ComputeHash($bytes)).Replace('-', '') }
    finally { $sha.Dispose() }
}
Check-Location
$raw = [IO.File]::ReadAllBytes($path)
if ((Digest $raw) -ne $before) { exit 4 }
# Latin-1 maps each byte one-to-one, retaining the existing encoding and BOM.
$codec = [Text.Encoding]::GetEncoding(28591)
$text = $codec.GetString($raw)
$offset = 0
if ($raw.Length -ge 3 -and $raw[0] -eq 239 -and $raw[1] -eq 187 -and $raw[2] -eq 191) { $offset = 3 }
$line = '127.0.0.1 homeassistant.local # managed by seenzus-gateway'
$body = $text.Substring($offset)
if ($remove) {
    $body = [regex]::Replace($body, '(?m)^' + [regex]::Escape($line) + '(?:\r?\n|\z)', '')
} else {
    if ($body -match '(?im)^[^#\r\n]*\s+homeassistant\.local\.?(?=\s|#|$)') { exit 4 }
    $body = $line + [char]13 + [char]10 + $body
}
$bytes = $codec.GetBytes($text.Substring(0, $offset) + $body)
if ((Digest $bytes) -ne $after) { exit 4 }
$tmp = [IO.Path]::Combine([IO.Path]::GetDirectoryName($path), [IO.Path]::GetRandomFileName())
$stream = [IO.File]::Open($tmp, 'CreateNew', 'Write', 'None')
try {
    try { $stream.Write($bytes, 0, $bytes.Length); $stream.Flush($true) }
    finally { $stream.Dispose() }
    if (!$remove) {
        $client = [Net.Sockets.TcpClient]::new()
        try {
            $client.ReceiveTimeout = 9000
            $client.Connect([Net.IPAddress]::Loopback, $port)
            $stream = $client.GetStream()
            $buf = [byte[]]::new(32)
            $read = 0
            $clock = [Diagnostics.Stopwatch]::StartNew()
            while ($read -lt 32) {
                $n = $stream.Read($buf, $read, 32 - $read)
                if (!$n -or $clock.ElapsedMilliseconds -gt 9500) { exit 4 }
                $read += $n
            }
            if ((Digest $buf) -ne $proof) { exit 4 }
        } catch { exit 4 } finally { $client.Dispose() }
    }
    if ($lease -cnotmatch '^[0-9a-f]{32}$') { exit 4 }
    $base = 'Global\SeenzusGatewayHosts-' + $lease
    $locked = $false
    $mutex = $grant = $null
    try {
        try {
            $mutex = [Threading.Mutex]::OpenExisting($base + '-lock')
            $grant = [Threading.EventWaitHandle]::OpenExisting($base + '-grant')
            $locked = $mutex.WaitOne(10000)
            if (!$locked -or !$grant.WaitOne(0)) { exit 4 }
        } catch { exit 4 }
        Check-Location
        if ((Digest ([IO.File]::ReadAllBytes($path))) -ne $before) { exit 4 }
        if (!$remove -and $clock.ElapsedMilliseconds -gt 10000) { exit 4 }
        [IO.File]::Replace($tmp, $path, [NullString]::Value, $false)
    } finally {
        if ($locked) { $mutex.ReleaseMutex() }
        if ($grant) { $grant.Dispose() }
        if ($mutex) { $mutex.Dispose() }
    }
} finally {
    [IO.File]::Delete($tmp)
}
exit 0
