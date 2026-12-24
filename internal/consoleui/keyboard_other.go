// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

//go:build !windows

package consoleui

import tea "github.com/charmbracelet/bubbletea"

func keyboardInput() []tea.ProgramOption { return nil }
