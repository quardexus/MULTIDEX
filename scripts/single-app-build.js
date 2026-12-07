const path = require('node:path');

function createSingleAppBuildPlan({
  config,
  version,
  ldbase,
  embeddedDexusLdflag,
  trustedUpdatePublicKey,
  trustedKeyLdflags,
  serverBinName: requestedServerBinName,
  outputDir = 'bin',
  rootDir = process.cwd(),
}) {
  const { name, command, workdir, title, embed, update_product: updateProduct, build } = config;
  const product = updateProduct || name;
  const embedPath = embed ? path.resolve(rootDir, embed) : '';
  const binFilename = embed ? path.basename(embed) : '';
  const buildTags = embed ? '-tags single' : '';
  const singleOut = path.join(outputDir, `${name}_${version}.exe`);
  const serverBinName = requestedServerBinName
    || (build && build.output ? path.basename(build.output) : '');
  const ldflags = `${ldbase} -H=windowsgui ${embeddedDexusLdflag}`
    + ` -X main.singleApp=${name}`
    + ` -X 'main.singleAppCommand=${command}'`
    + ` -X 'main.singleAppWorkdir=${workdir || ''}'`
    + ` -X 'main.singleAppTitle=${title || name}'`
    + (binFilename ? ` -X main.singleAppBin=${binFilename}` : '')
    + ` -X main.singleAppUpdateProduct=${product}`
    + ` -X main.singleAppVersion=${version}`
    + ` -X github.com/quardexus/multidex/internal/selfupdate.trustedPublicKey=${trustedUpdatePublicKey}`
    + ` ${trustedKeyLdflags}`;

  return {
    name,
    command,
    workdir: workdir || '',
    title: title || name,
    product,
    build,
    embedPath,
    binFilename,
    buildTags,
    singleOut,
    serverBinName,
    serverCopyPath: serverBinName ? path.join(outputDir, serverBinName) : '',
    appArtifactName: `${name}_${version}_windows_amd64.exe`,
    ldflags,
  };
}

module.exports = { createSingleAppBuildPlan };
