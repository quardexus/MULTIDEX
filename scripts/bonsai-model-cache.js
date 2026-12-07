// This function is embedded into the SHA-qualified browser worker. Model URLs
// include repository revisions, but unchanged weights retain their content hash.
// Resolve such an existing shard without copying, renaming or deleting bytes.
async function waveCutFindCachedModelShard(cache, url, file, entries) {
  const name = await cache.getNameFromURL(url);
  const [blob, metadata] = await Promise.all([cache.open(url), cache.getMetadata(name)]);
  if (blob?.size === file.bytes) return {name, blob, metadata};
  for (const entry of await entries()) {
    if (entry.name === name || entry.size !== file.bytes || entry.metadata?.originalSize !== file.bytes ||
        entry.metadata?.sha256 !== file.sha256) continue;
    const candidate = await cache.open(entry.name);
    if (candidate?.size === file.bytes) return {name: entry.name, blob: candidate, metadata: entry.metadata};
  }
  return {name, blob, metadata};
}

module.exports = {waveCutFindCachedModelShard};
