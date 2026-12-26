'use strict';
const fs = require('node:fs'), path = require('node:path'), {execFileSync} = require('node:child_process');

function prepareWebAssets(appRoot, goWork) {
  const target = path.join(appRoot, 'internal/web/webapp.zip');
  const childEnv = { ...process.env, GOWORK: goWork };
  delete childEnv.UPDATE_SIGNING_KEY;
  delete childEnv.AUTHOR_SIGNING_KEY;
  execFileSync('go', ['run', './scripts/zipdir.go', '--web', './internal/web/webapp', target], {
    cwd: appRoot, env: childEnv, stdio: 'inherit', windowsHide: true,
  });
  return {tag: 'packedweb', bytes: fs.statSync(target).size};
}
module.exports = {prepareWebAssets};
