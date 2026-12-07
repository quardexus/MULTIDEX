// The transcript owns one scroll position. Disclosures and history reads may
// finish later, but they must never restore a position from an earlier view or
// from before the reader moved. Observe actual turn boxes as well as the
// viewport: fonts, images and lazy content can resize a turn without a render.
export function createConversationScroll(messages, {visible, rendering}) {
  let following = true, heldAnchor = null, epoch = 0, disposed = false;
  let lastTop = messages.scrollTop;
  const measurable = () => !disposed && visible() && messages.clientHeight > 0;
  const atBottom = () => messages.scrollHeight - messages.clientHeight - messages.scrollTop <= 6;
  const invalidate = () => { epoch++; heldAnchor = null; };
  const capture = () => {
    if (!measurable()) return;
    const top = messages.scrollTop;
    // A plan, question or late font can create a gap before ResizeObserver
    // runs. Keep following until the position actually moves upward; native
    // scroll anchoring may also move it forward as content grows above it.
    if (!following || top < lastTop - 1) following = atBottom();
    lastTop = top;
  };
  const followBottom = () => {
    if (!measurable()) return;
    if (following) messages.scrollTop = messages.scrollHeight;
    lastTop = messages.scrollTop;
  };
  const onScroll = capture;
  const onResize = () => { capture(); followBottom(); };
  const inputs = ['wheel', 'touchstart', 'keydown', 'mousedown'];
  const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(onResize) : null;
  observer?.observe(messages);
  messages.addEventListener('scroll', onScroll, {passive: true});
  messages.addEventListener('load', followBottom, true);
  for (const name of inputs) messages.addEventListener(name, invalidate, {capture: true, passive: true});

  function preserve(anchor = null, fill = false) {
    // render() captures before resizing status/composer; measuring midway
    // through the same render would mistake its new geometry for user input.
    if (!rendering()) capture();
    const savedEpoch = epoch, stick = following;
    let top = null;
    if (anchor?.isConnected && measurable() && (!fill || anchor === heldAnchor)) {
      const box = messages.getBoundingClientRect(), rect = anchor.getBoundingClientRect();
      if (rect.bottom >= box.top && rect.top <= box.bottom) top = rect.top;
    }
    return () => {
      if (disposed || savedEpoch !== epoch || !measurable()) return;
      if (rendering()) { following = stick; return; }
      if (top !== null && anchor.isConnected) {
        messages.scrollTop += anchor.getBoundingClientRect().top - top;
        following = atBottom();
        lastTop = messages.scrollTop;
        if (!fill) heldAnchor = anchor;
      } else {
        following = stick;
        followBottom();
      }
    };
  }

  function preservePrepend() {
    // Track the first retained turn, not the entire scrollHeight delta. New
    // output can also arrive below the reader while the older page is in flight.
    const anchor = messages.querySelector('.agent-turn');
    const savedEpoch = epoch, top = anchor?.getBoundingClientRect().top;
    following = false;
    return () => {
      if (disposed || savedEpoch !== epoch || !anchor?.isConnected || !measurable()) return;
      messages.scrollTop += anchor.getBoundingClientRect().top - top;
      following = atBottom();
      lastTop = messages.scrollTop;
    };
  }

  return {
    capture, followBottom, preserve, preservePrepend, invalidate,
    reset() { invalidate(); following = true; lastTop = messages.scrollTop; },
    toBottom() { invalidate(); following = true; followBottom(); },
    observe(node) { observer?.observe(node); },
    unobserve(node) { observer?.unobserve(node); },
    dispose() {
      disposed = true; invalidate(); observer?.disconnect();
      messages.removeEventListener('scroll', onScroll);
      messages.removeEventListener('load', followBottom, true);
      for (const name of inputs) messages.removeEventListener(name, invalidate, true);
    },
  };
}
