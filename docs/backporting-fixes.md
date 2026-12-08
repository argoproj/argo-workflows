# Backporting Fixes

After your PR is merged into `main`, you may want to backport it to earlier releases.
You can backport a PR when:

* It is merged into `main`.
* It is a bug fix, or a dependency upgrade that fixes a known security issue.
* It does not introduce breaking changes.
* It targets a [supported release](releases.md#supported-versions).

Fixes for features that only exist on `main` do not need backporting.

## Automated Process

Add a `cherry-pick/x.y` label to your PR, where `x.y` is the release you want to backport to, for example `cherry-pick/4.1`.
Add one label for each release.
Anyone with [Argoproj membership](https://github.com/argoproj/argoproj/blob/main/community/membership.md) can add the label.
If you cannot add labels, ask a maintainer or the person who merged your PR to add them for you.

The cherry-pick bot runs when a labeled PR is merged, or when you add a label to a PR that is already merged.
For each label, it cherry-picks the merge commit onto the `release-x.y` branch and opens a PR titled `<original title> (cherry-pick #<PR number> for x.y)`.
It then comments on the original PR with a link to the backport PR.
An Approver must review and merge the backport PR once its CI passes.

If the cherry-pick fails, usually because of a merge conflict, the bot comments on the original PR with a link to the workflow logs.
You then need to backport the fix manually.

## Manual Process

To create a backport PR by hand:

```bash
git fetch upstream
git checkout -b backport-my-fix-to-x.y upstream/release-x.y
git cherry-pick <commit hash of your fix on main>
# Resolve any merge conflicts, then run `git cherry-pick --continue`
git push origin backport-my-fix-to-x.y
```

Open a PR against `release-x.y`, titled `<original title> (cherry-pick #<PR number> for x.y)`.

If you backport to more than one release, cherry-pick the resolved commit from your first backport rather than resolving the same conflicts again from `main`:

```bash
git rev-parse HEAD
# Note the commit hash
git checkout -b backport-my-fix-to-x.<y-1> upstream/release-x.<y-1>
git cherry-pick <commit hash from the previous backport>
# Resolve any merge conflicts, then run `git cherry-pick --continue`
git push origin backport-my-fix-to-x.<y-1>
```

Then open a PR against `release-x.<y-1>`.
