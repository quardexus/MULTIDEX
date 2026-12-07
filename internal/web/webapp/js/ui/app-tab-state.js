// A module tab represents a live application surface, not an installed-library
// bookmark. SSE lifecycle events close it quickly, while this snapshot helper
// is the authoritative repair path after a missed event or reconnect.
export function staleOpenAppNames(openNames, modules) {
  const live = new Set(
    (Array.isArray(modules) ? modules : [])
      .filter(module => module && (module.status === 'running' || module.status === 'starting'))
      .map(module => module.name)
      .filter(Boolean),
  );
  return [...(openNames || [])].filter(name => !live.has(name));
}
