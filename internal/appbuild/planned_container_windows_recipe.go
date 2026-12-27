// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package appbuild

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/quardexus/multidex/internal/stackmanager"
)

// Windows bases must match the actual daemon kernel family. Multidex never
// switches Docker modes or guesses that a Linux daemon can build Windows.
func windowsContainerFamily(osVersion string) (string, error) {
	if family := stackmanager.WindowsContainerFamily(osVersion); family != "" {
		return family, nil
	}
	return "", fmt.Errorf("Windows container recipes require a verified Server 2022 (20348) or Server 2025 (26100) engine kernel")
}

func windowsContainerRecipe(ctx context.Context, a Artifact, e PlanExecution, entry, root string, r containerRecipe) (containerRecipe, error) {
	if e.Docker.Arch != "amd64" {
		return r, fmt.Errorf("official Windows container recipes currently require amd64")
	}
	family, err := windowsContainerFamily(e.Docker.OSVersion)
	if err != nil {
		return r, err
	}
	p := strings.TrimPrefix(e.Spec.ProviderID, "multidex.")
	suffix := "windowsservercore-" + family
	base := map[string]string{"web": "python:3.14-" + suffix, "python": "python:3.14-" + suffix, "go": "golang:1.26-" + suffix, "jvm": "eclipse-temurin:25-jdk-" + suffix, "dotnet": "mcr.microsoft.com/dotnet/sdk:10.0-" + suffix}[p]
	if base == "" {
		return r, fmt.Errorf("Windows profile requires a separately verified official SDK image recipe")
	}
	r.Bases["SDK"] = base
	var b strings.Builder
	b.WriteString("FROM {{SDK}} AS build\nWORKDIR C:/src\nCOPY [\"src/\",\"C:/src/\"]\n")
	publish := "C:/src"
	runtime := base
	cmd := []string{}
	switch p {
	case "web":
		cmd = []string{"python", "-I", entry}
	case "python":
		if _, ok := fileByPath(a, "requirements.lock"); ok {
			b.WriteString(dockerJSON("RUN", "python", "-I", "-m", "pip", "--isolated", "install", "--require-hashes", "--only-binary=:all:", "--no-compile", "--target", "_vendor", "-r", "requirements.lock"))
		}
		b.WriteString(dockerJSON("RUN", "python", "-I", "-c", "import pathlib,py_compile,tempfile; [py_compile.compile(str(p),cfile=tempfile.mktemp(suffix='.pyc'),doraise=True) for p in pathlib.Path('.').rglob('*.py') if p.parts[0]!='_vendor']"))
		cmd = []string{"python", "-I", entry}
	case "go":
		b.WriteString("ENV CGO_ENABLED=0 GOTOOLCHAIN=local\n")
		arg := entry
		if arg != "." && !strings.HasPrefix(arg, "./") {
			arg = "./" + arg
		}
		b.WriteString(dockerJSON("RUN", "go", "build", "-mod=mod", "-trimpath", "-o", "C:/out/"+containerProgram+".exe", arg))
		publish = "C:/out"
		cmd = []string{"C:/app/" + containerProgram + ".exe"}
	case "jvm":
		main, files, javaErr := containerJavaMain(ctx, a, entry)
		if javaErr != nil {
			return r, javaErr
		}
		b.WriteString(dockerJSON("RUN", append([]string{"javac", "-encoding", "UTF-8", "-proc:none", "-d", "C:/classes"}, files...)...))
		b.WriteString(dockerJSON("RUN", "jar", "--create", "--file", "C:/app.jar", "--main-class", main, "-C", "C:/classes", "."))
		publish = "C:/app.jar"
		runtime = "eclipse-temurin:25-jre-" + suffix
		cmd = []string{"java", "-jar", "app.jar"}
	case "dotnet":
		project, projectErr := containerDotnetProject(ctx, a, entry)
		if projectErr != nil {
			return r, projectErr
		}
		b.WriteString(dockerJSON("RUN", "dotnet", "restore", project, "--locked-mode"))
		b.WriteString(dockerJSON("RUN", "dotnet", "publish", project, "--no-restore", "--configuration", "Release", "--no-self-contained", "--output", "C:/out"))
		script := `$ErrorActionPreference='Stop'; $files=@(Get-ChildItem -LiteralPath C:/out -Filter *.runtimeconfig.json); if ($files.Count -ne 1) { throw 'Expected one application runtime config' }; $name=$files[0].Name.Replace('.runtimeconfig.json','.dll'); $body='@dotnet "C:\app\'+$name+'" %*'; [IO.File]::WriteAllText('C:/out/mdx-start.cmd',$body,[Text.Encoding]::ASCII)`
		if err = writeFile(ctx, filepath.Join(root, "dotnet.ps1"), []byte(script), true); err != nil {
			return r, err
		}
		b.WriteString("COPY [\"dotnet.ps1\",\"C:/mdx-build.ps1\"]\n" + dockerJSON("RUN", "powershell", "-NoProfile", "-NonInteractive", "-File", "C:/mdx-build.ps1"))
		publish = "C:/out"
		runtime = "mcr.microsoft.com/dotnet/aspnet:10.0-" + suffix
		cmd = []string{"cmd", "/S", "/C", "C:\\app\\mdx-start.cmd"}
	}
	r.Bases["RUNTIME"] = runtime
	b.WriteString("FROM {{RUNTIME}}\nWORKDIR C:/app\nENV PORT=3000\nEXPOSE 3000\n")
	if publish == "C:/app.jar" {
		b.WriteString("COPY --from=build [\"C:/app.jar\",\"C:/app/app.jar\"]\n")
	} else {
		b.WriteString("COPY --from=build " + jsonArray(publish+"/", "C:/app/") + "\n")
	}
	if publish != "C:/src" {
		b.WriteString("COPY [\"assets/\",\"C:/app/\"]\n")
	}
	b.WriteString(dockerJSON("CMD", cmd...))
	r.Dockerfile = b.String()
	return r, nil
}
