// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// One clock for what never stops moving: twenty pictures a second for all of it, not the sixty and more of the screen.

const STEP_MS = 50;
const movers = new Set();
let timer = 0, frame = 0, last = 0;

function tick(now) {
  const passed = Math.min(0.2, Math.max(0, now - last) / 1000);
  frame = 0; last = now;
  if (!movers.size) return;
  timer = setTimeout(() => { timer = 0; frame = requestAnimationFrame(tick); }, STEP_MS - 8);
  for (const move of movers) move(passed, now / 1000);
}

// move gets the seconds since the last picture and the time. The answer stops it.
export function onSlowClock(move) {
  movers.add(move);
  if (!timer && !frame) { last = performance.now(); frame = requestAnimationFrame(tick); }
  return () => {
    if (!movers.delete(move) || movers.size) return;
    // tick queues the next timer before notifying subscribers. The last
    // subscriber may leave inside tick or while a frame awaits the display.
    if (timer) clearTimeout(timer);
    if (frame) cancelAnimationFrame(frame);
    timer = frame = 0;
  };
}

// What ends by itself, a transition for example, is left alone: held, it would never end.
const endless = animation => animation.playState === 'running' && animation.effect?.getComputedTiming().iterations === Infinity;

// The endless animations under node go on at their own pace, but in the pictures of this clock.
export function slowAnimations(node) {
  const held = new WeakSet();
  let stop = null, look = 0;
  const moving = () => node.checkVisibility?.({visibilityProperty: true}) === false ? []
    : node.getAnimations({subtree: true}).filter(animation => held.has(animation) || endless(animation));
  const move = passed => {
    const animations = moving();
    if (!animations.length) { stop(); stop = null; look = setTimeout(begin, 1000); return; }
    for (const animation of animations) {
      if (!held.has(animation)) { animation.pause(); held.add(animation); }
      animation.currentTime += passed * 1000;
    }
  };
  const begin = () => { if (moving().length) stop = onSlowClock(move); else look = setTimeout(begin, 1000); };
  begin();
  return () => { clearTimeout(look); stop?.(); };
}
