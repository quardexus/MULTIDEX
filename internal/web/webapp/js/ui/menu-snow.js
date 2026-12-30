// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

// Snow behind the main menu from December 24 to January 14; it piles up on the line above the version.
import { onSlowClock } from './slow-clock.js';

const STORAGE_KEY = 'mdx-menu-snow';
const FULL_SECONDS = 72 * 3600; // of an open page until the drift stops growing
const COLUMN = 2; // px of the drift's outline
const SOFT = [1, 1.6, 2.3, 3.2], STARS = [4, 5.4]; // radii, px

// The year its December belongs to, 0 outside the season.
export function snowSeason(now = new Date()) {
  const month = now.getMonth(), day = now.getDate();
  if (month === 11 && day >= 24) return now.getFullYear();
  return month === 0 && day < 14 ? now.getFullYear() - 1 : 0;
}

// Fast at first, then ever slower, up to 1.
export const driftLevel = seconds => Math.min(1, Math.max(0, seconds) / FULL_SECONDS) ** 0.4;

// The height in px at which the drift stops growing: hills that run out at both ends of the line.
export function driftLimit(x, width) {
  const edge = Math.min(x, width - x) / 18;
  if (edge <= 0) return 0;
  const hill = (centre, size, height) => height * Math.exp(-(((x / width - centre) / size) ** 2));
  const hills = hill(0.16, 0.12, 7) + hill(0.57, 0.17, 14) + hill(0.89, 0.08, 4);
  return Math.sin(Math.min(1, edge) * Math.PI / 2) * (9 + hills * Math.min(1, width / 150));
}

function savedSeconds(season) {
  try {
    const saved = JSON.parse(localStorage.getItem(STORAGE_KEY));
    return saved.season === season && saved.seconds > 0 ? Math.min(Number(saved.seconds), FULL_SECONDS) : 0;
  } catch (_) { return 0; }
}

export function initMenuSnow() {
  const menu = document.getElementById('sidebar'), footer = menu?.querySelector('.sidebar-footer');
  if (!footer) return;
  let snow = null, midnight = 0;
  const check = () => {
    const season = snowSeason();
    if ((snow?.season || 0) !== season) { snow?.end(); snow = season ? letItSnow(menu, footer, season) : null; }
    clearTimeout(midnight);
    midnight = setTimeout(check, new Date().setHours(24, 0, 1, 0) - Date.now());
  };
  document.addEventListener('visibilitychange', () => { if (!document.hidden) check(); });
  check();
}

function letItSnow(menu, footer, season) {
  const layer = name => {
    const canvas = document.createElement('canvas');
    canvas.className = name; canvas.setAttribute('aria-hidden', 'true');
    return canvas;
  };
  const air = layer('menu-snow'), drift = layer('menu-drift');
  const sky = air.getContext('2d'), ground = drift.getContext('2d');
  const preference = matchMedia('(prefers-reduced-motion: reduce)');
  const still = () => preference.matches && !document.documentElement.hasAttribute('data-mdx-rdp');
  let seconds = savedSeconds(season), counted = performance.now();
  let width = 0, height = 0, line = 0, lineStart = 0, floor = 0, scale = 1;
  let flakes = [], images = [], white = '', shade = '';
  let limit = [], fresh = [], heights = []; // px per column: the final drift, what fell lately, what is seen
  let inView = true, drawn = 0, stop = null;

  const grow = () => { const now = performance.now(); seconds += (now - counted) / 1000; counted = now; };
  const save = () => {
    grow();
    seconds = Math.max(seconds, savedSeconds(season));
    try { localStorage.setItem(STORAGE_KEY, JSON.stringify({season, seconds: Math.round(seconds)})); } catch (_) { /* sandboxed */ }
  };

  function flake(y) {
    const near = Math.random() ** 1.8, star = near > 0.45 && Math.random() < 0.4;
    return {
      x: Math.random() * width, y, near, rest: 0,
      image: star ? SOFT.length + (near > 0.75 ? 1 : 0) : Math.min(SOFT.length - 1, Math.floor(near * SOFT.length)),
      speed: 11 + near * 24 + Math.random() * 5, alpha: 0.4 + near * 0.55,
      sway: 3 + Math.random() * 8, pace: 0.4 + Math.random() * 0.6, phase: Math.random() * 7,
      angle: Math.random() * 7, spin: star ? (Math.random() - 0.5) * 0.9 : 0,
    };
  }

  function paintImages() {
    const colour = getComputedStyle(air).color, clear = colour.replace('rgb(', 'rgba(').replace(')', ', 0)');
    white = getComputedStyle(drift).color; shade = getComputedStyle(drift).getPropertyValue('--menu-snow-shade').trim();
    images = [...SOFT, ...STARS].map((radius, index) => {
      const image = document.createElement('canvas'), half = Math.ceil(radius + 1);
      image.width = image.height = Math.ceil(half * 2 * scale);
      const pen = image.getContext('2d');
      pen.scale(image.width / (half * 2), image.width / (half * 2)); pen.translate(half, half);
      if (index < SOFT.length) {
        const glow = pen.createRadialGradient(0, 0, 0, 0, 0, radius + 0.7);
        glow.addColorStop(0, colour); glow.addColorStop(0.4, colour); glow.addColorStop(1, clear);
        pen.fillStyle = glow; pen.fillRect(-half, -half, half * 2, half * 2);
      } else {
        pen.strokeStyle = colour; pen.lineWidth = 0.8; pen.lineCap = 'round'; pen.beginPath();
        for (let arm = 0; arm < 6; arm++) {
          pen.moveTo(0, 0); pen.lineTo(0, -radius);
          for (const side of [-1, 1]) { pen.moveTo(0, -radius * 0.55); pen.lineTo(side * radius * 0.28, -radius * 0.82); }
          pen.rotate(Math.PI / 3);
        }
        pen.stroke();
      }
      image.half = half;
      return image;
    });
  }

  function fit(canvas, w, h) {
    // Even assigning the current size clears the bitmap and resets its context.
    const pixels = Math.round(w * scale), rows = Math.round(h * scale);
    if (canvas.width !== pixels) canvas.width = pixels;
    if (canvas.height !== rows) canvas.height = rows;
  }

  function measure() {
    // Read layout before changing either canvas. During the sidebar transition
    // only the ground changes width. The falling layer stays on its own clock.
    const w = air.clientWidth, h = air.clientHeight, span = drift.clientWidth, depth = drift.clientHeight;
    lineStart = drift.offsetLeft - air.offsetLeft;
    const density = window.devicePixelRatio || 1;
    const repaint = !images.length || density !== scale;
    const resizeSky = repaint || w !== width || h !== height;
    scale = density;
    if (repaint) paintImages();
    if (resizeSky) {
      fit(air, w, h);
      if (w !== width) flakes = [];
      width = w; height = h;
      const wanted = Math.min(90, Math.round(width * height / 3000));
      flakes.length = Math.min(flakes.length, wanted);
      while (flakes.length < wanted) flakes.push(flake(Math.random() * height));
    }
    if (repaint || span !== line || depth !== floor) {
      fit(drift, span, depth);
      line = span; floor = depth;
      const columns = Math.floor(line / COLUMN) + 1;
      limit = Array.from({length: columns}, (_, i) => driftLimit(i * COLUMN, line));
      fresh = Array.from({length: columns}, (_, i) => fresh[i] || 0);
      drawDrift(0);
    }
    if (resizeSky) draw();
  }

  function drawDrift(passed) {
    grow();
    const level = driftLevel(seconds), fade = Math.exp(-passed / 70), spread = Math.min(0.4, passed * 0.06), old = fresh;
    fresh = old.map((value, i) => (value + ((old[i - 1] ?? value) + (old[i + 1] ?? value) - 2 * value) * spread / 2) * fade);
    heights = limit.map((most, i) => Math.min(most, most * level + fresh[i]));
    const top = Math.max(1, ...heights);
    const fill = depth => {
      ground.beginPath(); ground.moveTo(0, floor);
      heights.forEach((value, i) => ground.lineTo(i * COLUMN, floor - Math.max(0, value - depth)));
      ground.lineTo(line, floor); ground.fill();
    };
    ground.setTransform(scale, 0, 0, scale, 0, 0); ground.clearRect(0, 0, line, floor);
    ground.fillStyle = white; fill(0);
    ground.fillStyle = shade;
    for (let depth = 1.5; depth < top; depth++) fill(depth);
  }

  function land(one, at) {
    one.rest = 1.6;
    const centre = at / COLUMN, reach = 1 + one.near * 1.4;
    for (let i = Math.max(0, Math.floor(centre - 6)); i <= centre + 6 && i < fresh.length; i++) {
      fresh[i] += (0.2 + one.near * 0.35) * Math.exp(-(((i - centre) / reach) ** 2));
    }
  }

  function move(passed, now) {
    const wind = 6 * Math.sin(now / 19) + 3 * Math.sin(now / 7.3 + 1);
    for (let i = 0; i < flakes.length; i++) {
      const one = flakes[i];
      if (one.rest > 0) { one.rest -= passed; if (one.rest <= 0) flakes[i] = flake(-6); continue; }
      one.y += one.speed * passed; one.angle += one.spin * passed;
      const span = width + 12, at = one.x + one.sway * Math.sin(now * one.pace + one.phase) + wind * one.near;
      one.left = ((at + 6) % span + span) % span - 6;
      const along = one.left - lineStart;
      if (along >= 0 && along <= line) {
        if (one.y >= height - (heights[Math.round(along / COLUMN)] || 0) - 0.5) land(one, along);
      } else if (one.y > height) flakes[i] = flake(-6);
    }
  }

  function draw() {
    sky.setTransform(scale, 0, 0, scale, 0, 0); sky.clearRect(0, 0, width, height);
    if (still()) return;
    for (const one of flakes) {
      if (one.left === undefined) continue;
      const image = images[one.image], along = one.left - lineStart, beside = along < 0 || along > line;
      sky.globalAlpha = one.alpha * (one.rest > 0 ? one.rest / 1.6 : beside ? Math.max(0, Math.min(1, (height - one.y) / 40)) : 1);
      sky.setTransform(scale, 0, 0, scale, one.left * scale, one.y * scale);
      if (one.angle && one.image >= SOFT.length) sky.rotate(one.angle);
      sky.drawImage(image, -image.half, -image.half, image.half * 2, image.half * 2);
    }
    sky.globalAlpha = 1;
  }

  const moving = () => inView && !document.hidden && !still();
  const pause = () => { stop?.(); stop = null; };
  const play = () => { if (moving()) stop ??= onSlowClock(next); };
  function next(passed, now) {
    if (scale !== (window.devicePixelRatio || 1)) measure();
    move(passed, now);
    drawn += passed;
    if (drawn >= 0.2) { drawDrift(drawn); drawn = 0; }
    draw();
  }

  const settle = () => { save(); if (!moving()) drawDrift(0); };
  const visibility = () => { save(); if (moving()) play(); else pause(); };
  const motion = () => { pause(); draw(); play(); };
  const theme = () => { paintImages(); drawDrift(0); draw(); };
  menu.classList.add('snowing');
  footer.append(air, drift);
  const sizes = new ResizeObserver(measure), sight = new IntersectionObserver(seen => { inView = seen.at(-1).isIntersecting; visibility(); });
  sizes.observe(air); sizes.observe(drift); sight.observe(air);
  const minute = setInterval(settle, 60_000), life = new AbortController(), {signal} = life;
  document.addEventListener('visibilitychange', visibility, {signal});
  document.addEventListener('mdx:theme-changed', theme, {signal});
  window.addEventListener('pagehide', save, {signal});
  preference.addEventListener('change', motion, {signal});
  document.addEventListener('mdx:sidebar-motion', motion, {signal});
  play();

  return {season, end() {
    pause(); clearInterval(minute); life.abort(); sizes.disconnect(); sight.disconnect();
    air.remove(); drift.remove(); menu.classList.remove('snowing');
    try { localStorage.removeItem(STORAGE_KEY); } catch (_) { /* sandboxed */ }
  }};
}
