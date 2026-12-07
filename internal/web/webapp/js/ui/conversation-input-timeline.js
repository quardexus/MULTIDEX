// Native questions and forced messages may share a tool boundary. Keep their
// visible creation order without moving settled DOM nodes on every poll.
export function placeConversationInputs(container, step, previous, place, ...sources) {
  const entries=sources.flatMap(source=>source.itemsAfter(step));
  entries.sort((a,b)=>(Date.parse(a.at)||0)-(Date.parse(b.at)||0)||a.key.localeCompare(b.key));
  for(const entry of entries)previous=place(container,entry.node,previous);
  return previous;
}
