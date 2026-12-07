'use strict';
const fs = require('node:fs');
const path = require('node:path');

// Preserve each Mach-O slice, including its existing signature, byte for byte.
function universalDarwin(slices) {
  const alignment = 14, page = 2 ** alignment;
  let offset = page;
  const seen = new Set();
  const records = slices.map(bytes => {
    if (bytes.length < 32 || bytes.readUInt32LE(0) !== 0xfeedfacf)
      throw new Error('Expected a little-endian 64-bit Mach-O executable');
    const cpu = bytes.readUInt32LE(4), subtype = bytes.readUInt32LE(8);
    if (![0x01000007, 0x0100000c].includes(cpu) || seen.has(cpu))
      throw new Error('Expected one x64 and one arm64 macOS executable');
    seen.add(cpu);
    const record = {bytes, cpu, subtype, offset};
    offset = Math.ceil((offset + bytes.length) / page) * page;
    if (offset > 0xffffffff) throw new Error('Universal executable exceeds FAT32 offsets');
    return record;
  });
  if (seen.size !== 2) throw new Error('Both macOS architectures are required');
  const last = records.at(-1);
  const result = Buffer.alloc(last.offset + last.bytes.length);
  result.writeUInt32BE(0xcafebabe, 0);
  result.writeUInt32BE(records.length, 4);
  records.forEach((record, index) => {
    const at = 8 + index * 20;
    for (const [field, value] of [record.cpu, record.subtype, record.offset, record.bytes.length, alignment].entries())
      result.writeUInt32BE(value, at + field * 4);
    record.bytes.copy(result, record.offset);
  });
  return result;
}

function writeUniversalDarwin(destination, inputs) {
  const bytes = universalDarwin(inputs.map(input => fs.readFileSync(input)));
  fs.mkdirSync(path.dirname(destination), {recursive: true});
  const temporary = destination + `.building-${process.pid}`;
  let created = false;
  try {
    const fd = fs.openSync(temporary, 'wx', 0o755); created = true;
    try { fs.writeFileSync(fd, bytes); } finally { fs.closeSync(fd); }
    fs.renameSync(temporary, destination);
  } finally { if (created) fs.rmSync(temporary, {force: true}); }
}

if (require.main === module) {
  const [destination, ...inputs] = process.argv.slice(2);
  if (!destination || inputs.length !== 2) throw new Error('Usage: darwin-universal.js <output> <amd64> <arm64>');
  writeUniversalDarwin(destination, inputs);
}
module.exports = {universalDarwin, writeUniversalDarwin};
