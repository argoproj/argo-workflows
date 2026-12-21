import {randomUUID} from 'crypto';
import {existsSync, mkdirSync, readdirSync, rmSync, writeFileSync} from 'fs';
import {join} from 'path';
import type {Page} from '@playwright/test';
import {CoverageMapData, createCoverageMap} from 'istanbul-lib-coverage';

// With E2E_UI_COVERAGE_DIR set, the app (served by the webpack dev server with
// ARGO_UI_COVERAGE=true) counts coverage in window.__coverage__. A full page
// load starts the counters again, whether a test or the app itself started it,
// so each page adds its counters to sessionStorage as it unloads, and the test
// collects those and the last page's at its end. Each worker merges its tests'
// coverage and writes one file, which global-teardown turns into lcov.
const dir = process.env.E2E_UI_COVERAGE_DIR;
const workerCoverage = createCoverageMap({});

// The sessionStorage key for the coverage of the pages the tab has unloaded.
const unloadedKey = 'argo-e2e-coverage';

// stashOnUnload runs in each page before the app does. Nothing a page sends to
// Playwright as it unloads arrives, but a sessionStorage write does. Adding the
// counters to those already stashed, rather than stashing each page's, keeps the
// stash to the size of one page's coverage. Playwright turns off the back/forward
// cache, so a page that has unloaded never comes back to stash its counters again.
function stashOnUnload(key: string) {
    window.addEventListener('pagehide', () => {
        const coverage = (window as {__coverage__?: CoverageMapData}).__coverage__;
        if (!coverage) {
            return;
        }
        const stashed: CoverageMapData = JSON.parse(sessionStorage.getItem(key) ?? '{}');
        for (const [path, file] of Object.entries(coverage)) {
            const into = stashed[path];
            if (!into) {
                stashed[path] = file;
                continue;
            }
            for (const [k, n] of Object.entries(file.s)) {
                into.s[k] += n;
            }
            for (const [k, n] of Object.entries(file.f)) {
                into.f[k] += n;
            }
            for (const [k, counts] of Object.entries(file.b)) {
                counts.forEach((n, i) => (into.b[k][i] += n));
            }
        }
        sessionStorage.setItem(key, JSON.stringify(stashed));
    });
}

// trackCoverage sets page up to stash each document's coverage as it unloads, and
// returns a function that collects the stash and the current document's coverage.
// Playwright gives each test a new browser context, so the stash starts empty.
export async function trackCoverage(page: Page): Promise<() => Promise<void>> {
    if (!dir) {
        return async () => {};
    }
    await page.addInitScript(stashOnUnload, unloadedKey);
    return async () => {
        const coverage = await page
            .evaluate(key => [JSON.parse(sessionStorage.getItem(key) ?? '{}'), (window as {__coverage__?: CoverageMapData}).__coverage__ ?? {}], unloadedKey)
            .catch(() => []);
        for (const c of coverage) {
            workerCoverage.merge(c);
        }
    };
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
