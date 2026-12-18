'use strict'; /* eslint-env node */
/* eslint-disable @typescript-eslint/no-var-requires -- webpack loads this as CommonJS */

// Webpack loader that adds Istanbul coverage counters to the app's TypeScript,
// for measuring Playwright e2e coverage (ARGO_UI_COVERAGE=true, see README.md).
// It runs before esbuild-loader, on the TypeScript itself, so the counters map
// to the original source and are counted the same way as Jest's coverage.
const {createInstrumenter} = require('istanbul-lib-instrument');

const parserPlugins = ['typescript', 'classProperties', 'dynamicImport', 'importMeta', 'objectRestSpread', 'optionalCatchBinding', 'topLevelAwait'];
const options = {esModules: true, produceSourceMap: true, coverageVariable: '__coverage__'};
const instrumenters = {
    ts: createInstrumenter({...options, parserPlugins}),
    tsx: createInstrumenter({...options, parserPlugins: [...parserPlugins, 'jsx']})
};

module.exports = function instrumentLoader(source) {
    const instrumenter = this.resourcePath.endsWith('.tsx') ? instrumenters.tsx : instrumenters.ts;
    const code = instrumenter.instrumentSync(source, this.resourcePath);
    this.callback(null, code, instrumenter.lastSourceMap());
};
