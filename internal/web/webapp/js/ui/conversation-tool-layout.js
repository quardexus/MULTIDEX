// A turn can contain many model calls. Consecutive assistant content shares a
// bubble; build/install/context cards and status labels keep their own groups.
export function createConversationToolLayout(container, place) {
  const responses = new Map(); let current = null, keep = new Set();
  return {
    begin() { current = null; keep = new Set(); for (const response of responses.values()) response.tail = null; },
    step(view, step, previous, activityChanged = false, instructionsLoaded = false, projectCard = false) {
      const build = ['apps.stage', 'apps.dependencies', 'apps.build', 'apps.install'].includes(step.request?.tool);
      const context = step.request?.tool === 'context.optimize';
      view.group.classList.toggle('agent-build-step', build);
      view.group.classList.toggle('agent-context-step', context);
      view.group.classList.toggle('agent-activity-step', activityChanged);
      view.group.classList.toggle('agent-instructions-step', instructionsLoaded);
      view.group.classList.toggle('agent-project-step', projectCard);
      // Build results already group their status, Details, Files and Open app.
      // Keep that card standalone from admission onward, so saving its result
      // never reparents it or merges neighbouring build cards into one bubble.
      // Context optimization expands within the status pill's own outline.
      // Do not wrap it in an additional shared assistant bubble.
      // A visible mode change labels the following response from outside its
      // bubble. Repeated hidden mode records do not split ordinary tool groups.
      // Confirmed instruction labels and interactive project plan cards stand
      // outside adjacent tools and assistant bubbles.
      if (build || context || activityChanged || instructionsLoaded || projectCard) { current = null; view.response = null; return place(container, view.group, previous); }
      if (!current || previous !== current.node) {
        const key = step.id;
        current = responses.get(key);
        if (!current) {
          const node = document.createElement('div'); node.className = 'agent-msg agent-msg--assistant agent-tool-response';
          current = {node, key, tail: null}; responses.set(key, current);
        }
      }
      keep.add(current.key); view.response = current.node;
      if (previous !== current.node) place(container, current.node, previous);
      current.tail = place(current.node, view.group, current.tail);
      return current.node;
    },
    finish(answer, previous) {
      if (answer) {
        const response = current && previous === current.node ? current : null;
        answer.classList.toggle('agent-tool-answer', !!response);
        // Insert new steps before the retained answer. Neither later model
        // calls nor their deltas detach the existing text and tool scrollers.
        if (response) place(response.node, answer, response.tail);
        else place(container.parentNode, answer, container);
      }
      for (const [key, response] of responses) if (!keep.has(key)) { response.node.remove(); responses.delete(key); }
    },
    dispose() { for (const response of responses.values()) response.node.remove(); responses.clear(); current = null; },
  };
}
