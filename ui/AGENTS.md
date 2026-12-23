# UI

React 18 + TypeScript, webpack, rxjs observables (no Redux), `argo-ui` component library pinned to a git SHA. Feature areas map 1:1 to `src/` directories; API clients live in `src/shared/services`. `src/shared/pod-name.ts` must stay in sync with the controller's pod naming.

- Dev server: `yarn start` (:8080) proxies API and artifact routes to argo-server on :2746 (usually from `make start`).
- Tests: changes to what users see or do need a playwright spec in `e2e/tests/`: the playwright suite is what makes dependency upgrades (React, React Router, `argo-ui`, …) safe, and jest misses the breakage they cause. Add jest tests (`*.test.ts(x)` next to the source, `yarn test`) as well for logic that is easier to test in isolation. E2E: `make test-ui-e2e` (needs `make start AUTH_MODE=client`; first run: `yarn playwright install --with-deps chromium`); see `e2e/README.md` for how to write one.
- Lint: `yarn lint` (eslint `--fix` on `src` and `e2e`, then `tsc --noEmit` for both the app and `e2e/tsconfig.json`) — commit what `--fix` changes.
- The production bundle is embedded into the server binary via `ui/embed.go`.
