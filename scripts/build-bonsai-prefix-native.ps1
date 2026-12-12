param(
    [Parameter(Mandatory=$true)][string]$EmsdkRoot,
    [Parameter(Mandatory=$true)][string]$CMake,
    [Parameter(Mandatory=$true)][string]$Ninja,
    [string]$SourceRoot,
    [string]$DawnArchive,
    [string]$OutputDirectory,
    [switch]$PreparedSource,
    [switch]$WriteContract
)
$ErrorActionPreference = 'Stop'
$env:EMSDK_QUIET = '1'
$repo = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))
if (!$SourceRoot) { $SourceRoot = Join-Path $repo '.release-deps/kv-native-toolchain/wllama' }
if (!$OutputDirectory) { $OutputDirectory = Join-Path $repo '.release-deps/bonsai-prefix-native' }
if (!$DawnArchive) { $DawnArchive = Join-Path (Split-Path $EmsdkRoot -Parent) 'downloads/emdawnwebgpu_pkg-v20260317.182325.zip' }
$SourceRoot = [IO.Path]::GetFullPath($SourceRoot)
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
$patchRoot = Join-Path $PSScriptRoot 'bonsai-prefix-native'
$contractPath = Join-Path $patchRoot 'contract.json'
$utf8 = New-Object Text.UTF8Encoding($false)
$wllamaRevision = '912c18b75d4358c1405a64646b8dbe43a205943b'
$llamaRevision = '00fa7cb284cbf133fc426733bd64238a3588a33e'
$dawnSha = '8dcae86c630d76b6794b271c6572becba36f4237d132bee121a56638c3d76575'
$emscriptenVersion = '6.0.10'
$emsdkRevision = 'a2b92777574c2feda07994cd4f1079a3dfc151f8'
$emscriptenRelease = '666337b525e673e769121856d175f6f52b8ead64'

function Hash-File([string]$file) { return (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant() }
function Hash-Source([string]$file) {
    $text = [IO.File]::ReadAllText($file).Replace("`r`n", "`n")
    $hasher = [Security.Cryptography.SHA256]::Create()
    try { return ([BitConverter]::ToString($hasher.ComputeHash($utf8.GetBytes($text)))).Replace('-', '').ToLowerInvariant() }
    finally { $hasher.Dispose() }
}
function Invoke-Git([string[]]$arguments) {
    & git @arguments
    if ($LASTEXITCODE -ne 0) { throw "git failed: $($arguments[0])" }
}
function Quote-Cmd([string]$value) {
    if ($value -match '["&|<>^%!\r\n]') { throw "Unsupported shell metacharacter in build argument" }
    return '"' + $value + '"'
}
function Invoke-Toolchain([string]$tool, [string[]]$arguments) {
    $environmentScript = Join-Path $EmsdkRoot 'emsdk_env.bat'
    $command = 'call ' + (Quote-Cmd $environmentScript) + ' >nul && ' + ((@($tool) + $arguments | ForEach-Object { Quote-Cmd $_ }) -join ' ')
    # Some CMake compiler probes emit a.out into the invoking directory.
    # Keep those generated files in the explicit artifact tree, not the repo.
    New-Item -ItemType Directory -Force $OutputDirectory | Out-Null
    Push-Location $OutputDirectory
    try {
        & cmd /d /c $command
        if ($LASTEXITCODE -ne 0) { throw 'Pinned Emscripten command failed' }
    } finally { Pop-Location }
}

if ((& $CMake --version | Select-Object -First 1) -ne 'cmake version 3.31.8') { throw 'CMake 3.31.8 is required' }
if ((& $Ninja --version) -ne '1.12.1') { throw 'Ninja 1.12.1 is required' }
$compiler = Invoke-Toolchain (Join-Path $EmsdkRoot 'upstream/emscripten/emcc.exe') @('--version')
if (($compiler -join "`n") -notmatch 'emcc .*6\.0\.10(?:\s|$)') { throw 'Emscripten 6.0.10 is required (includes deterministic WebAssembly exception lowering)' }
if ((& git -C $EmsdkRoot rev-parse HEAD) -ne $emsdkRevision) { throw 'The pinned emsdk 6.0.10 checkout is required' }
$emsdkReleases = Get-Content -LiteralPath (Join-Path $EmsdkRoot 'emscripten-releases-tags.json') -Raw | ConvertFrom-Json
if ($emsdkReleases.releases.$emscriptenVersion -ne $emscriptenRelease) { throw 'Unexpected Emscripten release revision' }

$patchNames = @('base.patch', 'prefix.patch', 'bonsai2.patch', 'fp32-kv.patch', 'ptq1.patch', 'gpu-wait.patch')
$contract = $null
if (Test-Path -LiteralPath $contractPath) { $contract = Get-Content -LiteralPath $contractPath -Raw | ConvertFrom-Json }
if (!$WriteContract -and !$contract) { throw 'The reviewed native contract is missing' }
if (!$WriteContract -and $contract.fp32QuantizedKv -ne 'q4_0-flash/1') { throw 'The reviewed native FP32 quantized KV capability is missing' }
if (!$WriteContract -and $contract.ptq1 -ne 'ptq1-webgpu/1') { throw 'The reviewed native PTQ1_0 capability is missing' }
$toolchainFiles = [ordered]@{}
foreach ($relative in @('upstream/bin/clang.exe', 'upstream/bin/wasm-ld.exe', 'upstream/bin/wasm-opt.exe',
    'upstream/bin/wasm-emscripten-finalize.exe', 'upstream/emscripten/emcc.py', 'upstream/emscripten/tools/link.py')) {
    $hash = Hash-File (Join-Path $EmsdkRoot $relative)
    $toolchainFiles[$relative] = $hash
    if (!$WriteContract -and $contract.toolchainFiles.$relative -ne $hash) { throw "Unreviewed native toolchain file: $relative" }
}
if ((Hash-File (Join-Path $EmsdkRoot 'upstream/bin/clang++.exe')) -ne $toolchainFiles['upstream/bin/clang.exe']) {
    throw 'The C++ frontend differs from the pinned Clang binary'
}
if (!$WriteContract) {
    foreach ($name in $patchNames) {
        if ((Hash-File (Join-Path $patchRoot $name)) -ne $contract.patches.$name) { throw "Unreviewed native patch: $name" }
    }
}

if (!$PreparedSource) {
    if (Test-Path -LiteralPath $SourceRoot) { throw 'Source directory already exists; use a fresh directory or explicitly verify it with -PreparedSource' }
    Invoke-Git @('clone', '--no-checkout', 'https://github.com/ngxson/wllama.git', $SourceRoot)
    Invoke-Git @('-C', $SourceRoot, 'checkout', '--detach', $wllamaRevision)
    Invoke-Git @('-C', $SourceRoot, 'submodule', 'update', '--init', 'llama.cpp')
    Invoke-Git @('-C', (Join-Path $SourceRoot 'llama.cpp'), 'fetch', 'origin', $llamaRevision)
    Invoke-Git @('-C', (Join-Path $SourceRoot 'llama.cpp'), 'checkout', '--detach', $llamaRevision)
    foreach ($name in $patchNames) { Invoke-Git @('-C', $SourceRoot, 'apply', '--binary', (Join-Path $patchRoot $name)) }
}
if ((& git -C $SourceRoot rev-parse HEAD) -ne $wllamaRevision) { throw 'Wrong Wllama source revision' }
if ((& git -C (Join-Path $SourceRoot 'llama.cpp') rev-parse HEAD) -ne $llamaRevision) { throw 'Wrong llama.cpp source revision' }

if ($PreparedSource -and $WriteContract) {
    . (Join-Path $PSScriptRoot 'bonsai-prefix-native-source-check.ps1')
    Assert-NativePreparedSource -SourceRoot $SourceRoot -PatchRoot $patchRoot -PatchNames $patchNames `
        -WllamaRevision $wllamaRevision -LlamaRevision $llamaRevision -TemporaryRoot $OutputDirectory
}

$sourceFiles = [ordered]@{}
$changedPaths = foreach ($name in $patchNames) {
    Select-String -LiteralPath (Join-Path $patchRoot $name) -Pattern '^\+\+\+ b/(.+)$' | ForEach-Object { $_.Matches[0].Groups[1].Value }
}
foreach ($relative in ($changedPaths | Sort-Object -Unique)) {
    $hash = Hash-Source (Join-Path $SourceRoot $relative)
    $sourceFiles[$relative] = $hash
    if (!$WriteContract -and $contract.sourceFiles.$relative -ne $hash) { throw "Modified native source: $relative" }
}
# Do not accept unrelated tracked edits in a prepared checkout.
foreach ($relative in (& git -C $SourceRoot diff --name-only HEAD)) {
    if ($relative -ne 'llama.cpp' -and !$sourceFiles.Contains($relative)) { throw "Unpinned Wllama modification: $relative" }
}
foreach ($relative in (& git -C (Join-Path $SourceRoot 'llama.cpp') diff --name-only HEAD)) {
    if (!$sourceFiles.Contains('llama.cpp/' + $relative)) { throw "Unpinned llama.cpp modification: $relative" }
}

if (!(Test-Path -LiteralPath $DawnArchive)) {
    New-Item -ItemType Directory -Force (Split-Path $DawnArchive -Parent) | Out-Null
    Invoke-WebRequest -UseBasicParsing -Uri 'https://github.com/google/dawn/releases/download/v20260317.182325/emdawnwebgpu_pkg-v20260317.182325.zip' -OutFile $DawnArchive
}
if ((Hash-File $DawnArchive) -ne $dawnSha) { throw 'Dawn archive hash mismatch' }
$dawnRoot = Join-Path $SourceRoot 'build/emdawn'
Expand-Archive -LiteralPath $DawnArchive -DestinationPath $dawnRoot -Force
$sourceUnix = $SourceRoot.Replace('\', '/')
$dawnUnix = (Join-Path $dawnRoot 'emdawnwebgpu_pkg').Replace('\', '/')
# Never let a prior SDK's cached CMake compiler or object files enter a new
# toolchain qualification, even when reusing a verified source checkout.
$buildRoot = Join-Path $SourceRoot ('build-prefix-' + $emscriptenVersion + '-wasm64')
$pathMap = '-ffile-prefix-map=' + $sourceUnix + '=/source'
# Emscripten 6 probes implicit runtime libraries during project(). The upstream
# target options are applied later; make the ABI explicit before those probes
# so CMake never adds wasm32/no-exception libraries to the wasm64 target.
$abiFlags = '-m64 -fwasm-exceptions -pthread ' + $pathMap
Invoke-Toolchain (Join-Path $EmsdkRoot 'upstream/emscripten/emcmake.exe') @($CMake, '-S', $SourceRoot, '-B', $buildRoot, '-G', 'Ninja',
    '-DGGML_WEBGPU=ON', '-DGGML_WEBGPU_JSPI=ON', "-DEMDAWNWEBGPU_DIR=$dawnUnix", '-DWLLAMA_TEST_BACKEND=OFF',
    "-DCMAKE_MAKE_PROGRAM=$Ninja", '-DCMAKE_BUILD_TYPE=Release', "-DCMAKE_C_FLAGS=$abiFlags", "-DCMAKE_CXX_FLAGS=$abiFlags", '-DLLAMA_BUILD_NUMBER=1', '-DLLAMA_BUILD_COMMIT=00fa7cb')
# Verified source bytes can retain older timestamps after copying a prepared
# checkout. Rebuild every object so stale incremental output cannot qualify.
Invoke-Toolchain $CMake @('--build', $buildRoot, '--target', 'wllama', '--clean-first', '-j', '4')

$assets = [ordered]@{}
foreach ($name in @('wllama.js', 'wllama.wasm')) {
    $file = Join-Path $buildRoot $name
    $assets[$name] = [ordered]@{bytes=(Get-Item -LiteralPath $file).Length; sha256=(Hash-File $file)}
    if (!$WriteContract -and ($assets[$name].bytes -ne $contract.assets.$name.bytes -or $assets[$name].sha256 -ne $contract.assets.$name.sha256)) {
        throw "Native build differs from the reviewed contract: $name. Review source/toolchain differences before repinning."
    }
}
if ($WriteContract) {
    $patches = [ordered]@{}
    foreach ($name in $patchNames) { $patches[$name] = Hash-File (Join-Path $patchRoot $name) }
    $next = [ordered]@{version='wavecut-static-prefix-native/1'; bonsai2='pq2-hadamard-bf16-webgpu/1'; fp32QuantizedKv='q4_0-flash/1'; ptq1='ptq1-webgpu/1'; wllamaRevision=$wllamaRevision; llamaCppRevision=$llamaRevision;
        emscripten=$emscriptenVersion; emsdkRevision=$emsdkRevision; emscriptenRelease=$emscriptenRelease;
        llvmDeterminismFix='fd76c9bdf10383ae536d8c504dafe3bd91947d83'; cmake='3.31.8'; ninja='1.12.1'; dawnTag='v20260317.182325'; dawnSha256=$dawnSha;
        upstreamPatchSha256='c104c8424d58c63728eaa158374ec6ccbd1d6fea362a22f58b7a292fe0c6d186';
        flavor='jspi'; abi='wasm64-pthreads-legacy-wasm-exceptions'; buildType='Release'; filePrefixMap='/source'; llamaBuildNumber=1; toolchainFiles=$toolchainFiles;
        patches=$patches; sourceFiles=$sourceFiles; assets=$assets}
    [IO.File]::WriteAllText($contractPath, ($next | ConvertTo-Json -Depth 8).Replace("`r`n", "`n") + "`n", $utf8)
}
New-Item -ItemType Directory -Force $OutputDirectory | Out-Null
foreach ($name in @('wllama.js', 'wllama.wasm')) { Copy-Item -LiteralPath (Join-Path $buildRoot $name) -Destination (Join-Path $OutputDirectory $name) -Force }
Write-Output "Qualified native prefix runtime staged in $OutputDirectory"
