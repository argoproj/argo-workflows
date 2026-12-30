# Pull Requests

Use this checklist when raising a pull request.
The [pull request template](https://github.com/argoproj/argo-workflows/blob/main/.github/pull_request_template.md) mirrors it, and a bot will convert a PR back to draft if the template is not filled in.

## Before You Start

* Features need an associated issue, and should be discussed there before development.
* Changes without either unit or e2e tests are unlikely to be accepted.
* New dependencies must pass the [dependency tests](#dependencies).
* Documentation changes must follow the [docs contribution guide](doc-changes.md).

## Dependencies

Dependencies increase the risk of security issues and have on-going maintenance costs.

A new dependency must pass these tests:

* A strong use case.
* It has an acceptable license (e.g. MIT).
* It is actively maintained.
* It has no security issues.

Example, should we add `fasttemplate`, [view the Snyk report](https://snyk.io/advisor/golang/github.com/valyala/fasttemplate):

| Test                                    | Outcome                             |
|-----------------------------------------|-------------------------------------|
| A strong use case.                      | ❌ Fail. We can use `text/template`. |
| It has an acceptable license (e.g. MIT) | ✅ Pass. MIT license.               |
| It is actively maintained.              | ❌ Fail. Project is inactive.        |
| It has no security issues.              | ✅ Pass. No known security issues.  |

No, we should not add that dependency.

## Tests

Add tests at the level that fits the change:

* Go unit tests next to the code they test, run with `make test`.
* Go E2E tests in `test/e2e/`, for behavior that needs a running controller or Argo Server ([how to run them](running-locally.md#running-e2e-tests-locally)).
* UI unit tests (Jest) next to the code they test in `ui/src/`, run with `yarn --cwd ui test`.
* UI E2E tests (Playwright) in `ui/e2e/tests/`, for behavior that needs a real browser against a running stack ([how to run them](running-locally.md#running-ui-e2e-tests-locally)).

UI changes that alter what users see or do should include a Playwright test.
The Playwright suite is what makes upgrades to the UI's dependencies (React, React Router, `argo-ui` and the rest) safe.
Upgrades can break the UI in ways that Jest tests, which render components outside a real browser, don't catch.
Add Jest tests as well for logic that's easier to test in isolation.

### Test Fixtures

Put the Workflows and other manifests that Go tests use in YAML files under a `testdata` directory next to the test, not in string variables in the `_test.go` file.
This applies to both unit and E2E tests, and keeps the tests readable and the manifests easy to edit and lint.

For unit tests, name the directory after the test file: fixtures for `workflow/controller/operator_test.go` go in `workflow/controller/testdata/operator/`.
Load a fixture by passing its path, prefixed with `@`, to the `wfv1.MustUnmarshal` functions:

```go
wf := wfv1.MustUnmarshalWorkflow("@testdata/operator/resource-template.yaml")
```

The E2E `Given()` methods, such as `Workflow` and `WorkflowTemplate`, accept the same `@` paths, with fixtures in `test/e2e/testdata/`.

A fragment of a few lines, or YAML that the test builds at runtime, can stay inline.

Some existing tests still use inline manifests ([#13610](https://github.com/argoproj/argo-workflows/issues/13610)), so don't copy that style from them.
No automated check enforces this, but reviewers may block a PR that adds new inline manifests.

## Commits

Before you commit code and raise a PR, always run:

```bash
make pre-commit -B
```

* [Sign-off](https://probot.github.io/apps/dco) your commits.
* Use [Conventional Commit messages](https://www.conventionalcommits.org/en/v1.0.0/).

For example:

```bash
git commit --signoff -m 'fix: Fixed broken thing'
```

## Feature Description Files

When adding a new feature, you must create a feature description file, which is used to generate the release notes:

```bash
make feature-new
```

This creates a file in the `.features` directory, named after your current branch by default; override the name with `make feature-new FEATURE_FILENAME=my-awesome-feature`.
The file name isn't used by the tooling, it just needs to be unique to avoid collisions on merge.
Edit the file to describe your feature: the issue number is required, and the `Component` field must match one of the components in `hack/featuregen/components.go`.
Validate the file with `make features-validate` (also run by `pre-commit`), and preview its release notes entry with `make features-preview`.
Include the file in your PR.
If your PR extends a feature that has not been released yet, update that feature's existing file in `.features/pending/` instead of adding a new one, so the release notes get a single entry.

## Opening the PR

* Create the PR as draft, and mark it "Ready for review" once builds are green.
* The PR title must conform to [conventional commits](https://www.conventionalcommits.org/en/v1.0.0/), as it is used for the release notes.
* Replace `Fixes #TODO` with the issue this PR fixes, or remove the line if it does not fix an issue.
* Fill in every section of the pull request template: Motivation, Modifications, Verification, Documentation, and AI.
* Declare any use of generative AI tools in the `AI` section, following the [Argo project Generative AI policy](https://github.com/argoproj/argoproj/blob/main/community/genai.md); say "None" if no AI was used.
* When changes are requested, address them and then dismiss the review to get it reviewed again.
