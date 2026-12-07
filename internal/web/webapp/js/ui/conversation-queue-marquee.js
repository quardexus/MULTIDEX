// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Keep queue text moving independently of streamed conversation updates.
export function createQueueMarquee(viewport) {
  const content = document.createElement('span');
  content.className = 'agent-queued-text-content';
  const text = document.createElement('span');
  text.className = 'agent-queued-text-copy';
  text.dir = 'auto';
  const repeat = document.createElement('span');
  repeat.className = text.className;
  repeat.dir = 'auto';
  repeat.setAttribute('aria-hidden', 'true');
  const separator = document.createElement('span');
  separator.className = 'agent-queued-text-separator';
  separator.textContent = '·';
  separator.setAttribute('aria-hidden', 'true');
  content.append(text, repeat, separator);
  viewport.appendChild(content);
  let disposed = false, scheduled = false, distance = -1;

  function measure() {
    if (disposed || !viewport.clientWidth) return;
    const width = text.getBoundingClientRect().width;
    // One whole copy plus a small gap: the next copy is already entering when
    // the first leaves. At the loop boundary the visible pixels are identical.
    const next = width - viewport.clientWidth > 1 ? width + 32 : 0;
    if (next === distance) return;
    distance = next;
    viewport.classList.toggle('agent-queued-text--scrolling', distance > 0);
    viewport.tabIndex = distance > 0 ? 0 : -1;
    content.style.setProperty('--agent-queue-distance', `${distance}px`);
    content.style.setProperty('--agent-queue-duration', `${Math.max(4, distance / 28)}s`);
  }

  function schedule() {
    if (disposed || scheduled) return;
    scheduled = true;
    queueMicrotask(() => { scheduled = false; measure(); });
  }

  const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(schedule) : null;
  observer?.observe(viewport);
  observer?.observe(text);
  if (!observer) window.addEventListener('resize', schedule);
  return {
    setText(value) {
      if (disposed || text.textContent === value) return;
      text.textContent = repeat.textContent = value;
      schedule();
    },
    dispose() {
      disposed = true;
      observer?.disconnect();
      if (!observer) window.removeEventListener('resize', schedule);
    },
  };
}
