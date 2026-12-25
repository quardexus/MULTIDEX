// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package inference

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/agentkit"
)

// programFolders knows the files in the folders of PATH. Asking the disk for
// every agent, folder and extension instead takes half a minute on a busy
// Windows computer.
type programFolders []programFolder

type programFolder struct {
	path  string
	names map[string]bool // with and without extension; nil: cannot be listed
}

const programFolderReaders = 16

// Replaced only by tests.
var (
	lookProgram      = exec.LookPath
	listProgramNames = readProgramNames
	// A folder on an unreachable drive must not hold up the others.
	programFolderTimeout = 3 * time.Second
)

func readProgramFolders() programFolders {
	type answer struct {
		index int
		names map[string]bool
	}
	var paths []string
	seen := map[string]bool{}
	for _, path := range filepath.SplitList(os.Getenv("PATH")) {
		// exec.LookPath does not run programs of relative folders either.
		if path = filepath.Clean(path); filepath.IsAbs(path) && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	answers, readers := make(chan answer, len(paths)), make(chan struct{}, programFolderReaders)
	for i, path := range paths {
		go func() {
			readers <- struct{}{}
			defer func() { <-readers }()
			answers <- answer{i, listProgramNames(path)}
		}()
	}
	read := make([]programFolder, len(paths))
	late := time.After(programFolderTimeout)
	for waiting := len(paths); waiting > 0; waiting-- {
		select {
		case a := <-answers:
			read[a.index] = programFolder{paths[a.index], a.names}
		case <-late:
			waiting = 0
		}
	}
	folders := make(programFolders, 0, len(paths))
	for _, folder := range read {
		if folder.path != "" {
			folders = append(folders, folder)
		}
	}
	return folders
}

func readProgramNames(path string) map[string]bool {
	names := map[string]bool{}
	folder, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return names
	}
	if err != nil {
		return nil
	}
	defer folder.Close()
	files, err := folder.Readdirnames(-1)
	if err != nil {
		return nil
	}
	for _, file := range files {
		file = strings.ToLower(file)
		names[file] = true
		names[strings.TrimSuffix(file, filepath.Ext(file))] = true
	}
	return names
}

// find is exec.LookPath in these folders.
func (folders programFolders) find(name string) string {
	if filepath.Base(name) != name {
		return name // a configured path
	}
	for _, folder := range folders {
		if folder.names != nil && !folder.names[strings.ToLower(name)] {
			continue
		}
		if path, err := lookProgram(filepath.Join(folder.path, name)); err == nil {
			return path
		}
	}
	return ""
}

// locate replaces the program names of an agent by the files found for them.
func (folders programFolders) locate(agent agentkit.Definition) agentkit.Definition {
	names := agent.Binaries
	agent.Binaries = nil
	for _, name := range names {
		if path := folders.find(name); path != "" {
			agent.Binaries = append(agent.Binaries, path)
		}
	}
	return agent
}
