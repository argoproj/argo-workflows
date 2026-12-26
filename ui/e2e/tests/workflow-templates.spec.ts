import {ENV_FACTOR, NAMESPACE} from '../fixtures/auth';
import {expect, test} from '../fixtures/test';
import {echoWorkflowTemplate, TEMPLATE_MESSAGE} from '../fixtures/workflows';

// Workflow templates and cluster workflow templates share their editor and
// submit panel, so the same journeys run against both.
const KINDS = [
    {kind: 'workflow template', clusterScoped: false, label: 'workflows.argoproj.io/workflow-template'},
    {kind: 'cluster workflow template', clusterScoped: true, label: 'workflows.argoproj.io/cluster-workflow-template'}
];

for (const {kind, clusterScoped, label} of KINDS) {
    test.describe(kind, () => {
        test.use({clusterScopedTemplates: clusterScoped});

        test(`lists a ${kind} and opens its details`, async ({api, page, workflowTemplatePage}) => {
            const name = await api.createWorkflowTemplate(echoWorkflowTemplate(clusterScoped), clusterScoped);

            await workflowTemplatePage.gotoList();
            await workflowTemplatePage.openTemplate(name);

            await expect(page.locator('.top-bar__breadcrumbs-last-item')).toHaveText(name);
            // The Spec tab renders from the fetched template, not the URL, so its
            // parameter proves the details loaded.
            await workflowTemplatePage.openTab('Spec');
            await expect(workflowTemplatePage.specParameter('message')).toHaveText(TEMPLATE_MESSAGE);
        });

        test(`submits a workflow from a ${kind} and it runs to completion`, async ({api, workflowTemplatePage, workflowDetailsPage}) => {
            const template = await api.createWorkflowTemplate(echoWorkflowTemplate(clusterScoped), clusterScoped);

            await workflowTemplatePage.goto(template);
            await workflowTemplatePage.submit();

            // The submit panel redirects to the new workflow, whose name the server generated.
            const name = await workflowDetailsPage.currentWorkflowName();
            api.track(name);
            expect((await api.getWorkflow(name)).metadata.labels[label]).toBe(template);

            // As in workflow-submit.spec.ts, this run starts from scratch, so allow a
            // full pull-and-run, inside the (also scaled) per-test timeout.
            await workflowDetailsPage.openTab('Summary');
            await expect(workflowDetailsPage.summaryAttribute('Status')).toContainText('Succeeded', {timeout: 45_000 * ENV_FACTOR});
        });
    });
}

test('syncs the workflow template name pattern with the URL, reload and history', async ({api, page, workflowTemplatePage}) => {
    const suffix = Date.now().toString(36);
    const matching = await api.createWorkflowTemplate(echoWorkflowTemplate(false, `e2e-match-${suffix}-`));
    const other = await api.createWorkflowTemplate(echoWorkflowTemplate(false, `e2e-other-${suffix}-`));

    await page.goto(`workflow-templates/${NAMESPACE}?namePattern=${encodeURIComponent(matching)}&limit=500`);
    await expect(workflowTemplatePage.row(matching)).toBeVisible();
    await expect(workflowTemplatePage.row(other)).toBeHidden();
    // A bookmarked page cursor survives the first-render URL rewrite.
    await expect(page).toHaveURL(/limit=500/);

    await page.reload();
    await expect(page).toHaveURL(/limit=500/);
    await expect(workflowTemplatePage.row(matching)).toBeVisible();
    await expect(workflowTemplatePage.row(other)).toBeHidden();

    // Clearing the filter in-page pushes a history entry without the pattern.
    await page.locator('.wf-filters-container__title', {hasText: 'Name Contains'}).locator('..').locator('a').click();
    await expect(page).not.toHaveURL(/namePattern=/);
    await expect(workflowTemplatePage.row(other)).toBeVisible();

    await page.goBack();
    await expect(page).toHaveURL(/namePattern=/);
    await expect(workflowTemplatePage.row(matching)).toBeVisible();
    await expect(workflowTemplatePage.row(other)).toBeHidden();

    await page.goForward();
    await expect(workflowTemplatePage.row(other)).toBeVisible();

    // Pagination replaces the URL: Next page records the cursor, First
    // page clears it again, without pushing history entries.
    await page.goto(`workflow-templates/${NAMESPACE}?namePattern=${encodeURIComponent(suffix)}&limit=1`);
    await expect(page.getByRole('button', {name: /Next page/})).toBeEnabled();
    await page.getByRole('button', {name: /Next page/}).click();
    await expect(page).toHaveURL(/offset=/);
    await expect(page).toHaveURL(/limit=1/);
    await page.getByRole('button', {name: 'First page'}).click();
    await expect(page).not.toHaveURL(/offset=/);
    await expect(page).toHaveURL(/limit=1/);

    // A bookmarked limit of 0 ("all") is not honoured from the URL: it
    // falls back to a positive page size instead of selecting everything
    // for whoever opens the link.
    await page.goto(`workflow-templates/${NAMESPACE}?namePattern=${encodeURIComponent(suffix)}&limit=0`);
    await expect(page).not.toHaveURL(/limit=0(?:&|$)/);
    await expect(page.getByRole('button', {name: /Next page/})).toBeEnabled();
});
