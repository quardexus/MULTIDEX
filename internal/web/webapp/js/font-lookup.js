// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// The first text in a system font makes the browser search for it, up to 140 ms
// each on a busy computer: that held up the history and the first conversation.
// This worker makes the searches for the whole page while nobody waits.
const context = new OffscreenCanvas(1, 1).getContext('2d');
const stacks = ['Inter, system-ui, sans-serif', '"IBM Plex Mono", monospace', '"JetBrains Mono", Consolas, monospace', 'Rajdhani, sans-serif'];
const samples = ['Aя', '◉∅', '✓⚠', '📚', '→'];
for (const weight of [400, 600, 700]) {
  for (const stack of stacks) {
    for (const sample of samples) {
      context.font = `${weight} 14px ${stack}`;
      context.measureText(sample);
    }
  }
}
close();
