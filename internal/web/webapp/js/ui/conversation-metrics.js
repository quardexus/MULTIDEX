// Coalesce only displayed live numbers. Text, phase and the underlying snapshot
// continue immediately; one trailing timer publishes the latest value.
export function createConversationMetrics(write, {now = () => performance.now(), setTimer = (fn, ms) => setTimeout(fn, ms), clearTimer = id => clearTimeout(id)} = {}) {
  let key, shown, pending = null, timer = null, paintedAt = -Infinity, disposed = false;
  const cancel = () => { if (timer !== null) clearTimer(timer); timer = null; pending = null; };
  const paint = value => { paintedAt = now(); shown = value; write(value); };
  return {
    update(nextKey, value, immediate = false) {
      if (disposed) return;
      if (nextKey !== key || immediate || !value) {
        cancel(); key = nextKey;
        if (shown !== value) paint(value);
        return;
      }
      if (shown === value) { cancel(); return; }
      const delay = 500 - (now() - paintedAt);
      if (delay <= 0) { cancel(); paint(value); return; }
      pending = value;
      if (timer === null) timer = setTimer(() => {
        timer = null; const latest = pending; pending = null;
        if (!disposed && latest !== null) paint(latest);
      }, delay);
    },
    dispose() { disposed = true; cancel(); },
  };
}
