// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Requests that nobody waits for go one after another. A browser keeps six
// connections to the host, and the checks of all running modules at the start
// held up everything the window itself asked for.
export function createBackgroundLane(places = 1) {
  const waiting = [];
  let taken = 0;
  const next = () => {
    while (taken < places && waiting.length) { taken++; waiting.shift()(); }
  };
  // ready resolves when it may begin. skip lets it begin now, without a place;
  // leave gives the place away and may be called at any time.
  function enter() {
    let begin, held = false, left = false;
    const ready = new Promise(resolve => { begin = resolve; });
    const start = () => { held = true; begin(); };
    const skip = () => {
      const at = waiting.indexOf(start);
      if (at >= 0) { waiting.splice(at, 1); begin(); }
    };
    waiting.push(start);
    next();
    return {
      ready, skip,
      leave() {
        if (left) return;
        left = true;
        skip();
        if (held) { taken--; next(); }
      },
    };
  }
  return { enter };
}
