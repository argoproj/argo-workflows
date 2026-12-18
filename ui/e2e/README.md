# UI E2E tests (Playwright)

Browser-level end-to-end tests for the Argo Workflows UI. Unlike the Jest unit
tests (`yarn test`), these drive a real browser against a live stack.

## Running locally

Start the dev stack in one terminal (Tilt serves the UI on http://localhost:8080):

```bash
make start AUTH_MODE=client 
```

Then, in another terminal:

```bash
yarn --cwd ui install
yarn --cwd ui playwright install --with-deps chromium   # first run only
yarn --cwd ui e2e                            # headless
yarn --cwd ui e2e:ui                         # interactive/headed debugging
yarn --cwd ui playwright show-report         # open the last HTML report
```

## NixOS

Playwright's bundled browsers are dynamically linked against a standard FHS and
fail to start on NixOS (`error while loading shared libraries: libglib-2.0.so.0`).
NixOS has `nix-ld`, so provide the browser's libraries via `NIX_LD_LIBRARY_PATH`
and the bundled binary runs as-is (this covers headless, `--headed`, and `--ui`
mode, whose UI shell is also a bundled browser):

```bash
export NIX_LD_LIBRARY_PATH="$(nix eval --impure --raw --expr 'with import <nixpkgs> {}; lib.makeLibraryPath [
  glib nspr nss atk at-spi2-atk at-spi2-core cups dbus expat libdrm mesa libgbm
  libxkbcommon pango cairo alsa-lib fontconfig freetype gtk3 gdk-pixbuf systemdLibs
  xorg.libX11 xorg.libXcomposite xorg.libXdamage xorg.libXext xorg.libXfixes
  xorg.libXrandr xorg.libXrender xorg.libXtst xorg.libXi xorg.libxcb xorg.libxshmfence
]')${NIX_LD_LIBRARY_PATH:+:$NIX_LD_LIBRARY_PATH}"
yarn --cwd ui e2e:ui
```

Add that export to your dev shell (`shell.nix` / direnv) so it is always set.

If you run the dev stack inside a **devcontainer** (VS Code + Tilt), the browser
running on your host reaches the UI through a forwarded port. The argo-server
rejects workflow API calls that cross the container boundary (you'll see the UI
load but `401` on `/api/v1/workflows`). Run the browser where the API is reached
cleanly instead: either run the suite inside the devcontainer, or run a host-side
`yarn --cwd ui start` against a host `kubectl port-forward svc/argo-server 2746:2746`
and point the tests at it with `ARGO_UI_BASE_URL`.

## How it works

- **Auth** (`e2e/global-setup.ts`): reads the `argo-server` service-account token
  (the same secret the Go e2e suite uses) and writes a Playwright storage state
  containing the `authorization` cookie, so tests start logged in. Override the
  token with `ARGO_TOKEN`, or point at a different UI with `ARGO_UI_BASE_URL`,
  which may include a base href (`http://localhost:8080/argo/` for a stack
  started with `make start BASE_HREF=/argo/`): every path in the suite is
  relative to it.
- **Backend state** (`e2e/fixtures/api.ts`): tests seed workflows, workflow
  templates and cron workflows over the REST API, and wait for a workflow's
  terminal phase *before* asserting on the rendered page, so rendering never
  races the controller. The one exception is `workflow-live-update.spec.ts`,
  which watches a workflow run to completion in the browser on purpose, to
  cover the server-sent-events watch. Everything seeded is cleaned up on
  teardown; resources the *browser* creates (submit, resubmit, the create
  panels) are handed to `api.track()` so they are cleaned up too.
- **The workflow archive** (`persistence.archive`, on in the `mysql` and
  `postgres` profiles): the suite runs with it on or off. With it on, the
  workflow list also serves archived workflows, a workflow is only settled once
  the controller has archived it (`waitForPhase` waits for that too), and
  teardown deletes archived copies as well, failing the test if a completed
  workflow is never archived. Specs that depend on it ask
  `api.archiveEnabled()` and assert, skip or `fixme` accordingly; to run those
  locally, start the stack with `make start PROFILE=mysql AUTH_MODE=client`.
- **Page objects** (`e2e/pages/`) centralise selectors. Prefer role/text/href
  locators; add a `data-testid` only when nothing stable exists.

Timeouts scale by `E2E_ENV_FACTOR` (set to `2` in CI) to absorb runner
contention.

## Writing a test

- Add a spec to the `e2e/tests/*.spec.ts` file for the area you changed, or a
  new file when there is none.
- Import `test` and `expect` from `e2e/fixtures/test.ts`, not from
  `@playwright/test`. It provides the `api` client and the page objects, and
  fails the test on any uncaught exception in the page.
- Seed backend state with the `api` fixture (shared manifests are in
  `e2e/fixtures/workflows.ts`). Wait for a workflow to settle
  (`api.waitForPhase`) before asserting on the page.
- Pass the name of anything the browser creates to `api.track()` so teardown
  deletes it. Pass the kind too when it isn't a workflow, for example
  `api.track(name, 'cronWorkflow')`.
- Put selectors in a page object under `e2e/pages/`, extending an existing one
  where it fits.
- Navigate with paths relative to the base URL (no leading `/`), so the spec
  also passes under a base href.
- If the spec depends on the workflow archive, check `api.archiveEnabled()`.
- Run `yarn --cwd ui lint` (it type-checks `e2e/` too) and the suite locally
  before you push.

## What CI runs

The `e2e-ui` job runs the suite three times, so both the bundle users get and
the dev server contributors use are covered:

- against the **production bundle** argo-server embeds, served by argo-server
  itself at `:2746`;
- against the **webpack dev server** at `:8080`, whose proxy forwards API,
  artifact and auth routes to argo-server — the `devServer` block in
  `webpack.config.js`, including the server-sent-events streams the logs and
  live-update tests depend on;
- against the dev server again under a **base href** (`/argo/`), with
  argo-server started with `--base-href=/argo/` to match. The dev server's
  `pathRewrite` is then the prefix-stripping proxy a sub-path deployment needs
  in front of argo-server, which serves its API at `/api/` regardless.

The first two passes run with the workflow archive on (the `mysql` profile) and
the base-href pass with it off (`minimal`), so the UI is covered both ways.

`E2E_RUN` names each pass so results and reports land in their own
sub-directory of `test-results/` and `playwright-report/`.

## Coverage

On pushes to `main`, CI measures the code coverage of the dev-server pass and
uploads it to Codecov under the `ui-e2e` flag.

The dev server adds Istanbul coverage counters to the app's TypeScript when it
runs with `ARGO_UI_COVERAGE=true` (`e2e/instrument-loader.js`, before
esbuild). With `E2E_UI_COVERAGE_DIR` set, the `page` fixture collects the
counters before each `page.goto` and `page.reload`, since a full page load
starts them again, and at the end of each test. Each worker writes its merged
coverage to that directory, and `global-teardown.ts` turns it into
`lcov.info`. `global-setup.ts` first removes an earlier run's files from it. To measure it locally:

```bash
ARGO_UI_COVERAGE=true make start AUTH_MODE=client   # Tilt's dev server inherits it
E2E_UI_COVERAGE_DIR=$PWD/ui/e2e-coverage yarn --cwd ui e2e
```

What it doesn't cover:

- the production bundle: the counters are only in the dev server's build;
- pages the app reloads itself, for example after logging in or out, which
  lose the coverage collected since the last load.

Its line counting is close to, but not the same as, the Jest coverage under the
`ui` flag. Jest compiles the TypeScript to CommonJS first, so it counts
`import` and `export` lines as code, and this doesn't.
