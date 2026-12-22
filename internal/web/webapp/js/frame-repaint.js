// The browser does not render a hidden module frame. When its tab is opened it
// first shows the last picture it has, still in the previous theme. So each
// hidden frame is rendered once, unseen, right after a switch.
const PAINT_LIMIT_MS = 1000;
const SETTLE_MS = 60; // the compositor takes the reported frame a little later

let switches = 0, requests = 0, running = false;

const rendered = frame => frame.getClientRects().length > 0;

// frames() lists the loaded module frames. request(frame, id) sends the current
// context; the module SDK answers with the same id once it is painted.
export async function repaintHiddenFrames(frames, request) {
  switches++;
  if (running) return;
  running = true;
  try {
    for (let handled = 0; handled !== switches;) {
      handled = switches;
      const hidden = frames().filter(frame => !rendered(frame))
        .sort((a, b) => b.classList.contains('active') - a.classList.contains('active')); // the last open tab first
      for (const frame of hidden) {
        if (handled !== switches) break; // switched again: start over
        if (frame.isConnected && !rendered(frame)) await paintUnseen(frame, request);
      }
    }
  } finally { running = false; }
}

async function paintUnseen(frame, request) {
  const section = frame.closest('.content-section');
  if (section) reserveRealSize(section);
  section?.classList.add('content-section--repainting');
  frame.classList.add('app-iframe--repainting');
  frame.setAttribute('tabindex', '-1'); // Tab must not enter what nobody sees
  try { await painted(frame, request); }
  finally {
    if (!frame.inert) frame.removeAttribute('tabindex');
    frame.classList.remove('app-iframe--repainting');
    section?.classList.remove('content-section--repainting');
  }
}

// Another size would make the module lay itself out again when it is opened.
function reserveRealSize(section) {
  const area = section.parentElement, style = getComputedStyle(area);
  const inner = (size, before, after) => `${size - parseFloat(before) - parseFloat(after)}px`;
  section.style.setProperty('--repaint-width', inner(area.offsetWidth, style.paddingLeft, style.paddingRight));
  section.style.setProperty('--repaint-height', inner(area.offsetHeight, style.paddingTop, style.paddingBottom));
}

function painted(frame, request) {
  const id = ++requests;
  return new Promise(resolve => {
    const finish = () => { clearTimeout(limit); window.removeEventListener('message', answer); resolve(); };
    const answer = event => {
      if (event.source === frame.contentWindow && event.data?.type === 'multidex:ui:repainted' && event.data.id === id) setTimeout(finish, SETTLE_MS);
    };
    const limit = setTimeout(finish, PAINT_LIMIT_MS);
    window.addEventListener('message', answer);
    request(frame, id);
  });
}
