// Select the highest supported Multidex standard (1.1 preferred over 1.0),
// not the app release. Bare legacy objects remain accepted only for 1.0/schema 1.
export function currentAppContract(api) {
  const isBare = !Array.isArray(api);
  const contracts = Array.isArray(api) ? api : api ? [api] : [];
  if (contracts.length === 0 || contracts.length > (isBare ? 1 : 2)) return null;
  const seen = new Set();
  let chosen = null;
  for (const contract of contracts) {
    if (!contract || typeof contract !== 'object' || Array.isArray(contract)) return null;
    if (Object.hasOwn(contract, 'version') && Object.hasOwn(contract, 'schema')) return null;
    let normalized = null;
    if (contract.version === '1.0' || contract.version === '1' || (!Object.hasOwn(contract, 'version') && contract.schema === 1)) {
      normalized = '1.0';
    } else if (!isBare && contract.version === '1.1') {
      normalized = '1.1';
    } else {
      return null;
    }
    if (seen.has(normalized)) return null;
    seen.add(normalized);
    if (!chosen || normalized === '1.1') chosen = contract;
  }
  return chosen;
}
