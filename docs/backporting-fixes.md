# Backporting Fixes

After your PR is merged into `main`, you may want to backport it to earlier releases.
You can backport a PR when:

* It is merged into `main`.
* It is a bug fix, a docs fix, a CI fix the release pipeline needs, or a dependency upgrade that fixes a known security issue.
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
The fix then needs a manual backport, as described below.

## Manual Process

When the bot cannot cherry-pick a fix, anyone can backport it by hand, usually the PR's author or the maintainer who merged it.
How you do the cherry-pick and resolve the conflicts is up to you.

Open the backport PR against `release-x.y` and give it the title the bot would have used:

`<original title> (cherry-pick #<PR number> for x.y)`

For example, `fix(server): stop workflow log requests without logOptions from panicking (cherry-pick #17760 for 4.1)`.
Keeping manual and bot backports in one format keeps them easy to find and makes the release notes consistent.
