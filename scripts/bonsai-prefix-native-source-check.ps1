# Reconstruct the complete native patch chain from pinned Git blobs. A prepared
# source tree must not silently become a new contract when older edits are absent.
function Invoke-NativeSourceGit([string]$Directory, [string[]]$Arguments) {
    $info = New-Object Diagnostics.ProcessStartInfo
    $info.FileName = 'git'
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $info.StandardOutputEncoding = New-Object Text.UTF8Encoding($false)
    $info.StandardErrorEncoding = New-Object Text.UTF8Encoding($false)
    $all = @('-C', $Directory) + $Arguments
    if ($info.PSObject.Properties.Name -contains 'ArgumentList') {
        foreach ($argument in $all) { $info.ArgumentList.Add($argument) }
    } else {
        $info.Arguments = ($all | ForEach-Object {
            $escaped = [regex]::Replace($_, '(\\*)"', '$1$1\"')
            $escaped = [regex]::Replace($escaped, '(\\+)$', '$1$1')
            '"' + $escaped + '"'
        }) -join ' '
    }
    $process = New-Object Diagnostics.Process
    $process.StartInfo = $info
    try {
        [void]$process.Start()
        $stdout = $process.StandardOutput.ReadToEndAsync()
        $stderr = $process.StandardError.ReadToEndAsync()
        $process.WaitForExit()
        return [pscustomobject]@{Code=$process.ExitCode; Text=$stdout.GetAwaiter().GetResult(); Error=$stderr.GetAwaiter().GetResult()}
    } finally { $process.Dispose() }
}

function Assert-NativePreparedSource {
    param(
        [Parameter(Mandatory=$true)][string]$SourceRoot,
        [Parameter(Mandatory=$true)][string]$PatchRoot,
        [Parameter(Mandatory=$true)][string[]]$PatchNames,
        [Parameter(Mandatory=$true)][string]$WllamaRevision,
        [Parameter(Mandatory=$true)][string]$LlamaRevision,
        [Parameter(Mandatory=$true)][string]$TemporaryRoot
    )
    $utf8 = New-Object Text.UTF8Encoding($false)
    $sourceRootFull = [IO.Path]::GetFullPath($SourceRoot)
    $temporaryRootFull = [IO.Path]::GetFullPath($TemporaryRoot)
    $replayRoot = [IO.Path]::GetFullPath((Join-Path $temporaryRootFull ('source-replay-' + [Guid]::NewGuid().ToString('N'))))
    $temporaryPrefix = $temporaryRootFull.TrimEnd([char[]]'\/') + [IO.Path]::DirectorySeparatorChar
    if (!$replayRoot.StartsWith($temporaryPrefix, [StringComparison]::OrdinalIgnoreCase)) { throw 'Native source replay escaped its temporary root' }
    $relativePaths = @(foreach ($name in $PatchNames) {
        Select-String -LiteralPath (Join-Path $PatchRoot $name) -Pattern '^\+\+\+ b/(.+)$' | ForEach-Object { $_.Matches[0].Groups[1].Value }
    }) | Sort-Object -Unique
    if (!$relativePaths.Count) { throw 'Native source patch chain has no source files' }
    New-Item -ItemType Directory -Force $replayRoot | Out-Null
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        foreach ($relative in $relativePaths) {
            if ([IO.Path]::IsPathRooted($relative) -or $relative -match '(^|[\\/])\.\.([\\/]|$)') { throw "Unsafe native patch path: $relative" }
            $repository = $sourceRootFull
            $revision = $WllamaRevision
            $gitPath = $relative
            if ($relative.StartsWith('llama.cpp/')) {
                $repository = Join-Path $sourceRootFull 'llama.cpp'
                $revision = $LlamaRevision
                $gitPath = $relative.Substring('llama.cpp/'.Length)
            }
            $identity = $revision + ':' + $gitPath
            $blob = Invoke-NativeSourceGit $repository @('cat-file', 'blob', $identity)
            if ($blob.Code -ne 0) {
                # New files are created by the patch. A missing baseline for a
                # modified file will be rejected by git apply below.
                $exists = Invoke-NativeSourceGit $repository @('cat-file', '-e', $revision)
                if ($exists.Code -ne 0) { throw "Missing native source revision: $revision" }
                continue
            }
            $destination = Join-Path $replayRoot $relative
            New-Item -ItemType Directory -Force (Split-Path $destination -Parent) | Out-Null
            [IO.File]::WriteAllText($destination, $blob.Text, $utf8)
        }
        $init = Invoke-NativeSourceGit $replayRoot @('init', '--quiet')
        if ($init.Code -ne 0) { throw "Cannot initialize native source replay: $($init.Error)" }
        foreach ($name in $PatchNames) {
            $applied = Invoke-NativeSourceGit $replayRoot @('-c', 'core.autocrlf=false', 'apply', '--binary', '--whitespace=nowarn', (Join-Path $PatchRoot $name))
            if ($applied.Code -ne 0) { throw "Native patch chain cannot be replayed at ${name}: $($applied.Error)" }
        }
        foreach ($relative in $relativePaths) {
            $expected = [IO.File]::ReadAllText((Join-Path $replayRoot $relative)).Replace("`r`n", "`n")
            $actual = [IO.File]::ReadAllText((Join-Path $sourceRootFull $relative)).Replace("`r`n", "`n")
            $expectedHash = [BitConverter]::ToString($sha.ComputeHash($utf8.GetBytes($expected)))
            $actualHash = [BitConverter]::ToString($sha.ComputeHash($utf8.GetBytes($actual)))
            if ($actualHash -ne $expectedHash) { throw "Prepared native source differs from the complete pinned patch chain: $relative" }
        }
        Write-Output "Verified $($relativePaths.Count) prepared source files against the complete pinned patch chain"
    } finally {
        $sha.Dispose()
        # The absolute target was checked to be a freshly created direct child
        # of TemporaryRoot before any files were written.
        Remove-Item -LiteralPath $replayRoot -Recurse -Force
    }
}
