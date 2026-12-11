// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Command zipdir creates a deterministic, deflated ZIP from a directory.
// It is used by release packaging scripts because platform tar implementations
// do not agree on whether `tar -a -cf file.zip` creates a real ZIP archive.
package main

import (
	"archive/zip"
	"compress/flate"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	web := flag.Bool("web", false, "maximum text compression, store already compressed WOFF2")
	flag.Parse()
	if flag.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: zipdir <source-directory> <output.zip>")
		os.Exit(2)
	}
	if err := writeZipOptions(flag.Arg(0), flag.Arg(1), *web); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func writeZip(sourceDir, outputPath string) (retErr error) {
	return writeZipOptions(sourceDir, outputPath, false)
}

func writeZipOptions(sourceDir, outputPath string, web bool) (retErr error) {
	root, err := filepath.Abs(sourceDir)
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("zip source is not a directory: %s", sourceDir)
	}

	var files []string
	err = filepath.WalkDir(root, func(filePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type().IsRegular() {
			files = append(files, filePath)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)

	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return err
	}
	out, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := out.Close(); retErr == nil {
			retErr = closeErr
		}
	}()

	archive := zip.NewWriter(out)
	if web {
		archive.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) { return flate.NewWriter(out, flate.BestCompression) })
	}
	defer func() {
		if closeErr := archive.Close(); retErr == nil {
			retErr = closeErr
		}
	}()

	for _, filePath := range files {
		relative, err := filepath.Rel(root, filePath)
		if err != nil {
			return err
		}
		entryName := strings.ReplaceAll(relative, string(filepath.Separator), "/")
		source, err := os.Open(filePath)
		if err != nil {
			return err
		}
		method := uint16(zip.Deflate)
		if web && strings.HasSuffix(entryName, ".woff2") {
			method = zip.Store
		}
		writer, err := archive.CreateHeader(&zip.FileHeader{Name: entryName, Method: method})
		if err == nil {
			_, err = io.Copy(writer, source)
		}
		closeErr := source.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}
