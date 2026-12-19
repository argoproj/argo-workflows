import {existsSync, readdirSync, readFileSync} from 'fs';
import {join, resolve} from 'path';
import {createCoverageMap} from 'istanbul-lib-coverage';
import {createContext} from 'istanbul-lib-report';
import {create} from 'istanbul-reports';

// Merges the workers' coverage (see fixtures/coverage.ts) into lcov.info, with
// paths relative to the repository root, as the Jest coverage upload has them.
export default function globalTeardown() {
    const dir = process.env.E2E_UI_COVERAGE_DIR;
    // a run where no test loaded a page writes no coverage
    const files = dir && existsSync(dir) ? readdirSync(dir).filter(f => f.endsWith('.json')) : [];
    if (!dir || files.length === 0) {
        return;
    }
    const coverage = createCoverageMap({});
    for (const file of files) {
        coverage.merge(JSON.parse(readFileSync(join(dir, file), 'utf8')));
    }
    const context = createContext({dir, coverageMap: coverage});
    create('lcovonly', {file: 'lcov.info', projectRoot: resolve(__dirname, '../..')}).execute(context);
}
