import {expect, test} from '../fixtures/test';
import {markdownWorkflow} from '../fixtures/workflows';

test('previews Markdown artifacts without loading embedded content', async ({api, page, workflowDetailsPage}) => {
    const markdown = [
        '# Run summary',
        '',
        '| Task | Result |',
        '| --- | --- |',
        '| Build | Passed |',
        '',
        '[Details](https://example.org) ![Chart](https://example.org/chart.png)',
        '',
        '<img src="https://example.org/raw.png">'
    ].join('\n');
    const name = await api.submitWorkflow(markdownWorkflow(markdown));
    await api.waitForPhase(name, 'Succeeded');

    await page.addInitScript(() => localStorage.setItem('FirstTimeUserPanel/ArtifactPanel', 'true'));
    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.node('report.md').click();

    const panel = page.locator('.workflow-details__step-info');
    await expect(panel.getByRole('heading', {name: 'Run summary'})).toBeVisible();
    await expect(panel.getByRole('cell', {name: 'Passed'})).toBeVisible();
    await expect(panel.getByText('Details Chart')).toBeVisible();
    await expect(panel.locator('img, iframe')).toHaveCount(0);
    await expect(panel.getByRole('link', {name: 'Details'})).toHaveCount(0);
    await expect(panel.getByRole('button', {name: 'report.md'})).toBeVisible();
});

test('browses a directory whose artifact key ends in .md', async ({api, page, workflowDetailsPage}) => {
    const name = await api.submitWorkflow(markdownWorkflow('# Run summary', 'summary.md'));
    await api.waitForPhase(name, 'Succeeded');

    await page.addInitScript(() => localStorage.setItem('FirstTimeUserPanel/ArtifactPanel', 'true'));
    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.node('report.md').click();

    const listing = page.frameLocator('.workflow-details__step-info iframe');
    await expect(listing.getByRole('link', {name: 'summary.md'})).toBeVisible();
});
