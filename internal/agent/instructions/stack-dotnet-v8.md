# C# / .NET — self-contained and framework-dependent

The existing self-contained profile ID is multidex.dotnet/http.

A ready projects.plan for an available exact native target lists this topic.
The profile requires a complete pinned .NET SDK 8 or later. Select one .csproj
as entrypoint, or a directory containing exactly one .csproj. It verifies the
actual selected SDK version; an incompatible global.json is an actionable
project/toolchain mismatch, not permission to switch SDK silently.

Minimal template: Demo.csproj, Program.cs, packages.lock.json, frontend assets
and icon.svg. Use a TargetFramework supported by the selected SDK. Produce a
real dependency lock for the chosen framework/RID and include it in the source;
the host restores with --locked-mode. It publishes Release as self-contained
for the exact RID, without AOT or single-file packaging. Preserve AssemblyName:
publish must yield one apphost with matching .deps.json and .runtimeconfig.json.
Multiple apphosts, NativeAOT and custom publish workflows need separate profiles.

The process CWD is its published directory. Include required assets/config with
CopyToOutputDirectory/CopyToPublishDirectory; a file present only in development
sources will be absent from an explicitly source-omitted package. The host
retains actual publish files and its native dependencies, never the SDK folder.
The self-contained app does not require a separately installed .NET SDK/runtime
on the destination. OS libraries may still be required; native smoke proves
only the target it actually runs on.

Choose multidex.dotnet/framework-dependent-http when the destination should
provide a .NET runtime separately. Build still needs an SDK; this profile
publishes --self-contained false and UseAppHost=false, retains the application
DLL/deps/runtimeconfig plus assets, and launches through a verified dotnet host.
The package records actual Microsoft.NETCore.App (and Microsoft.AspNetCore.App,
when used) versions, independently of the SDK version. The generated runtime
config pins the selected installed framework patch with rollForward disabled.
Install requires an environment containing every exact recorded framework;
attach/prepare that environment instead of substituting a nearby SDK version.
A runtime-only dotnet installation can be attached for running packages but is
never offered as a build SDK. Source include/omit works for both profiles.
Other frameworks and NativeAOT remain explicit unsupported profile choices.

Listen on the host-assigned PORT, root GET /health, GUI / and business /api
(Multidex reverse-proxies /v1/<app-name>/* stripping that prefix without
rewriting bodies or redirects). In frontend HTML/JS/CSS use module-relative URLs
(fetch('api/...'), src="app.js" — never leading /api/... or /app.js), and avoid
HTML response compression or root-absolute redirects. Read build/server for full
HTTP, reverse-proxy, initialization and data contracts. Declare useful module
API ("1.0" or "1.1") methods for agent/intermodule access.
Pass plan_ref/plan_revision to apps.stage and apps.build; source omission is an explicit
project choice and never an automatic consequence of compiled output.
