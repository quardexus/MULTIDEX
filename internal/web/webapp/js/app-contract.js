// Select the sole currently supported Multidex standard, not the app release.
// Accept the old object/schema representation while installed apps migrate.
export function currentAppContract(api) {
  const contracts = Array.isArray(api) ? api : api ? [api] : [];
  if (contracts.length !== 1) return null;
  const contract = contracts[0];
  if (!contract || typeof contract !== 'object' || Array.isArray(contract)) return null;
  if (Object.hasOwn(contract, 'version') && Object.hasOwn(contract, 'schema')) return null;
  return (contract.version === '1.0' || contract.version === '1' || (!Object.hasOwn(contract, 'version') && contract.schema === 1)) ? contract : null;
}
