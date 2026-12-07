//go:build darwin

// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package securematerial

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

func newOSKeyStore() (keyStore, string, string) {
	return &keychainStore{service: keychainService, account: keychainAccount, run: runSecurityTool, exists: regularFileExists}, LocationKeychain, ""
}

// runSecurityTool runs /usr/bin/security; a key travels only on its stdin
// and stdout pipes.
func runSecurityTool(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, int, error) {
	command := exec.CommandContext(ctx, securityToolPath, args...)
	if stdin != nil {
		command.Stdin = bytes.NewReader(stdin)
	}
	stdout, stderr := &cappedBuffer{}, &cappedBuffer{}
	command.Stdout, command.Stderr = stdout, stderr
	command.WaitDelay = time.Second
	err := command.Run()
	if ctx.Err() != nil {
		return nil, nil, -1, fmt.Errorf("security %s did not finish in time", args[0])
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return stdout.Bytes(), stderr.Bytes(), exit.ExitCode(), nil
	}
	if err != nil {
		return nil, nil, -1, err
	}
	return stdout.Bytes(), stderr.Bytes(), 0, nil
}

func regularFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// cappedBuffer keeps the first 64 KiB of a stream and discards the rest.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := 64<<10 - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}
