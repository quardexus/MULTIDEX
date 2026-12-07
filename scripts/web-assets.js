'use strict';
const fs = require('node:fs'), path = require('node:path'), {execFileSync} = require('node:child_process');

function prepareWebAssets(appRoot, goWork) {
  const target = path.join(appRoot, 'internal/web/webapp.zip');
  execFileSync('go', ['run', './scripts/zipdir.go', '--web', './internal/web/webapp', target], {
    cwd: appRoot, env: {...process.env, GOWORK: goWork}, stdio: 'inherit', windowsHide: true,
  });
  return {tag: 'packedweb', bytes: fs.statSync(target).size};
}
module.exports = {prepareWebAssets};
