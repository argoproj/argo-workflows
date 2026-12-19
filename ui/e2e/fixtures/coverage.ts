import {randomUUID} from 'crypto';
import {existsSync, mkdirSync, readdirSync, rmSync, writeFileSync} from 'fs';
import {join} from 'path';
import type {Page} from '@playwright/test';
import {CoverageMapData, createCoverageMap} from 'istanbul-lib-coverage';

// With E2E_UI_COVERAGE_DIR set, the app (served by the webpack dev server with
// ARGO_UI_COVERAGE=true) counts coverage in window.__coverage__. A full page
// load starts the counters again, so collect them before each one as well as
// at the end of the test. Each worker merges its tests' coverage and writes one
// file, which global-teardown turns into lcov.
const dir = process.env.E2E_UI_COVERAGE_DIR;
const workerCoverage = createCoverageMap({});

// collect takes the page's counters and sets them back to zero, so a later
// collection from the same document, such as after a navigation that failed,
// doesn't count them again.
async function collect(page: Page) {
    const coverage = await page
        .evaluate(() => {
            const counters = (window as unknown as {__coverage__?: CoverageMapData}).__coverage__;
            if (!counters) {
                return undefined;
            }
            const taken: CoverageMapData = JSON.parse(JSON.stringify(counters));
            for (const file of Object.values(counters)) {
                for (const key of Object.keys(file.s)) {
                    file.s[key] = 0;
                }
                for (const key of Object.keys(file.f)) {
                    file.f[key] = 0;
                }
                for (const branch of Object.values(file.b)) {
                    branch.fill(0);
                }
            }
            return taken;
        })
        .catch(() => undefined);
    if (coverage) {
        workerCoverage.merge(coverage);
    }
}

// trackCoverage collects page's coverage before each navigation that reloads it,
// and returns a function that collects what is left.
export function trackCoverage(page: Page): () => Promise<void> {
    if (!dir) {
        return async () => {};
    }
    const goto = page.goto.bind(page);
    page.goto = async (...args) => {
        await collect(page);
        return goto(...args);
    };
    const reload = page.reload.bind(page);
    page.reload = async (...args) => {
        await collect(page);
        return reload(...args);
    };
    return () => collect(page);
}

// clearCoverage removes an earlier run's files from the coverage directory, so the
// report only has this run's coverage. global-setup calls it before any worker starts.
export function clearCoverage() {
    if (!dir || !existsSync(dir)) {
        return;
    }
    for (const file of readdirSync(dir).filter(f => f.endsWith('.json') || f === 'lcov.info')) {
        rmSync(join(dir, file));
    }
}

export function writeWorkerCoverage() {
    if (!dir || workerCoverage.files().length === 0) {
        return;
    }
    mkdirSync(dir, {recursive: true});
    writeFileSync(join(dir, `${randomUUID()}.json`), JSON.stringify(workerCoverage.toJSON()));
}
