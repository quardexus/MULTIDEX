// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package consoleui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/quardexus/multidex/internal/consoletext"
)

func buildLogo(title string) []string {
	letters := map[rune][]string{
		'A': {" ███ ", "█   █", "█   █", "█████", "█   █", "█   █", "█   █"},
		'D': {"████ ", "█   █", "█   █", "█   █", "█   █", "█   █", "████ "},
		'E': {"█████", "█    ", "█    ", "████ ", "█    ", "█    ", "█████"},
		'I': {"█████", "  █  ", "  █  ", "  █  ", "  █  ", "  █  ", "█████"},
		'L': {"█    ", "█    ", "█    ", "█    ", "█    ", "█    ", "█████"},
		'M': {"█   █", "██ ██", "█ █ █", "█   █", "█   █", "█   █", "█   █"},
		'N': {"█   █", "██  █", "██  █", "█ █ █", "█  ██", "█  ██", "█   █"},
		'R': {"████ ", "█   █", "█   █", "████ ", "█ █  ", "█  █ ", "█   █"},
		'S': {" ████", "█    ", "█    ", " ███ ", "    █", "    █", "████ "},
		'T': {"█████", "  █  ", "  █  ", "  █  ", "  █  ", "  █  ", "  █  "},
		'U': {"█   █", "█   █", "█   █", "█   █", "█   █", "█   █", " ███ "},
		'X': {"█   █", "█   █", " █ █ ", "  █  ", " █ █ ", "█   █", "█   █"},
	}
	rows := make([]string, 7)
	for _, character := range title {
		glyph, ok := letters[character]
		if !ok {
			continue
		}
		for row := range rows {
			if rows[row] != "" {
				rows[row] += " "
			}
			rows[row] += glyph[row]
		}
	}
	if strings.TrimSpace(strings.Join(rows, "")) == "" {
		return []string{title}
	}
	for index := range rows {
		rows[index] = cyan.Render(rows[index])
	}
	return rows
}

func box(content string, width, height int) string {
	width, height = max(1, width), max(1, height)
	if width < 3 || height < 3 {
		return fitBlock(content, width, height)
	}
	innerHeight := height - 2
	lines := strings.Split(content, "\n")
	content = fill(lines, innerHeight)
	return lipgloss.NewStyle().Width(width-2).Height(height-2).
		MaxWidth(width).MaxHeight(height).Border(lipgloss.RoundedBorder()).
		BorderForeground(border).Padding(0, 1).Render(content)
}

func row(label, text string, width int) string {
	labelWidth := clamp(width/3, 6, 13)
	valueWidth := max(1, width-labelWidth-1)
	return dim.Render(padCells(consoletext.Line(label+":", labelWidth), labelWidth)) + " " + value.Render(consoletext.Line(text, valueWidth))
}

// wrappedRow is row for a value people need whole, such as a path.
func wrappedRow(label, text string, width int) []string {
	labelWidth := clamp(width/3, 6, 13)
	lines := consoletext.Wrap(text, max(1, width-labelWidth-1))
	if len(lines) < 2 {
		return []string{row(label, text, width)}
	}
	for index, line := range lines {
		if index > 0 {
			label = ""
		} else {
			label = consoletext.Line(label+":", labelWidth)
		}
		lines[index] = dim.Render(padCells(label, labelWidth)) + " " + value.Render(line)
	}
	return lines
}

func fill(lines []string, height int) string {
	height = max(0, height)
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func fitStyledLine(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(text) <= width {
		return text
	}
	return ansi.Truncate(text, width, "")
}

func padCells(text string, width int) string {
	length := ansi.StringWidth(text)
	if length >= width {
		return fitStyledLine(text, width)
	}
	return text + strings.Repeat(" ", width-length)
}

func fitBlock(content string, width, height int) string {
	lines := strings.Split(content, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for index := range lines {
		lines[index] = fitStyledLine(lines[index], width)
	}
	return strings.Join(lines, "\n")
}

func centerBlock(lines []string, width, height int) string {
	if height <= 0 || width <= 0 {
		return ""
	}
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	top := max(0, (height-len(lines))/2)
	out := make([]string, 0, height)
	for index := 0; index < top; index++ {
		out = append(out, "")
	}
	for _, line := range lines {
		line = fitStyledLine(line, width)
		left := max(0, (width-ansi.StringWidth(line))/2)
		out = append(out, strings.Repeat(" ", left)+line)
	}
	for len(out) < height {
		out = append(out, "")
	}
	return strings.Join(out, "\n")
}

func joinScreen(width, height int, header, body, footer string) string {
	parts := []string{fitStyledLine(header, width)}
	if height > 1 {
		parts = append(parts, fitBlock(body, width, max(0, height-2)))
	}
	if height > 2 {
		parts = append(parts, fitStyledLine(footer, width))
	}
	return fitBlock(strings.Join(parts, "\n"), width, height)
}

func formatDuration(duration time.Duration) string {
	return fmt.Sprintf("%02d:%02d:%02d", int(duration.Hours()), int(duration.Minutes())%60, int(duration.Seconds())%60)
}

func formatBytes(size int64) string {
	if size <= 0 {
		return "—"
	}
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	value, suffix := float64(size)/1024, "KiB"
	if value >= 1024 {
		value, suffix = value/1024, "MiB"
	}
	if value >= 1024 {
		value, suffix = value/1024, "GiB"
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}

func formatElapsed(elapsed time.Duration) string {
	if elapsed < time.Second {
		return fmt.Sprintf("%d ms", elapsed.Milliseconds())
	}
	return fmt.Sprintf("%.1f s", elapsed.Seconds())
}

func cellWidth(text string) int { return ansi.StringWidth(consoletext.Line(text, 1<<20)) }

func styledLines(style lipgloss.Style, lines []string) []string {
	out := make([]string, len(lines))
	for index, line := range lines {
		out[index] = style.Render(line)
	}
	return out
}

func indented(lines []string) []string {
	out := make([]string, len(lines))
	for index, line := range lines {
		out[index] = "  " + line
	}
	return out
}

func emptyAs(text, fallback string) string {
	if strings.TrimSpace(text) == "" {
		return fallback
	}
	return text
}

func clamp(value, low, high int) int {
	if high < low {
		return low
	}
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}
