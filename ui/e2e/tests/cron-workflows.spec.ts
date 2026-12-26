import {NAMESPACE} from '../fixtures/auth';
import {expect, test} from '../fixtures/test';
import {cronWorkflow, withLabels} from '../fixtures/workflows';

test('creates a cron workflow from the UI and lists it with its schedule', async ({api, cronWorkflowPage}) => {
    await cronWorkflowPage.gotoList();
    await cronWorkflowPage.createExample();

    // The example manifest names itself, so the name is only knowable once the
    // UI has redirected to the new cron workflow's details page. Its schedule is
    // every minute, so it may spawn a workflow before teardown deletes it;
    // Kubernetes garbage-collects that along with it.
    const name = await cronWorkflowPage.currentName();
    api.track(name, 'cronWorkflow');

    await cronWorkflowPage.gotoList();

    const row = cronWorkflowPage.rowContainer(name);
    await expect(row).toContainText('* * * * *');
    // The cron expression's description, rendered by cronstrue.
    await expect(row).toContainText('Every minute');
});

test('suspends and resumes a cron workflow from the details page', async ({api, cronWorkflowPage}) => {
    const name = await api.createCronWorkflow(cronWorkflow());
    const suspended = async () => (await api.getCronWorkflow(name)).spec.suspend ?? false;

    await cronWorkflowPage.goto(name);

    // The toolbar offers exactly one of Suspend and Resume, whichever applies,
    // and flips only once the server has answered, so the stored state can be
    // checked straight after.
    await cronWorkflowPage.operation('Suspend').click();
    await expect(cronWorkflowPage.operation('Resume')).toBeVisible();
    await expect(cronWorkflowPage.operation('Suspend')).toBeHidden();
    expect(await suspended()).toBe(true);

    await cronWorkflowPage.operation('Resume').click();
    await expect(cronWorkflowPage.operation('Suspend')).toBeVisible();
    await expect(cronWorkflowPage.operation('Resume')).toBeHidden();
    expect(await suspended()).toBe(false);
});

test('syncs list label and state filters with the URL, reload and history', async ({api, cronWorkflowPage, page}) => {
    // A private label scopes the list to just these two workflows.
    const filterValue = `e2e-${Date.now()}`;
    const running = await api.createCronWorkflow(withLabels(cronWorkflow(), {'e2e-filter': filterValue, 'e2e-kind': filterValue}));
    const suspendedResource = withLabels(cronWorkflow(), {'e2e-filter': filterValue});
    (suspendedResource.spec as {suspend?: boolean}).suspend = true;
    const suspended = await api.createCronWorkflow(suspendedResource);

    // Repeated label params both apply: only the workflow carrying both
    // labels is listed, even though the other matches the first label.
    const label = encodeURIComponent(`e2e-filter=${filterValue}`);
    const secondLabel = encodeURIComponent(`e2e-kind=${filterValue}`);
    await page.goto(`cron-workflows/${NAMESPACE}?label=${label}&label=${secondLabel}`);
    await expect(cronWorkflowPage.row(running)).toBeVisible();
    await expect(cronWorkflowPage.row(suspended)).toBeHidden();

    await page.goto(`cron-workflows/${NAMESPACE}?label=${label}&state=Running`);
    await expect(cronWorkflowPage.row(running)).toBeVisible();
    await expect(cronWorkflowPage.row(suspended)).toBeHidden();

    // Reloading keeps the filtered view from the URL.
    await page.reload();
    await expect(cronWorkflowPage.row(running)).toBeVisible();
    await expect(cronWorkflowPage.row(suspended)).toBeHidden();

    // Selecting Suspended as well shows everything and drops the state param;
    // then deselecting Running leaves only Suspended in the URL and the list.
    const filters = page.locator('.wf-filters-container');
    await filters.getByText('Suspended', {exact: true}).click();
    await expect(cronWorkflowPage.row(suspended)).toBeVisible();
    await filters.getByText('Running', {exact: true}).click();
    await expect(page).toHaveURL(/state=Suspended/);
    await expect(cronWorkflowPage.row(running)).toBeHidden();
    await expect(cronWorkflowPage.row(suspended)).toBeVisible();

    // Back restores the previous filter selections, Forward reapplies them.
    await page.goBack();
    await expect(cronWorkflowPage.row(running)).toBeVisible();
    await expect(cronWorkflowPage.row(suspended)).toBeVisible();
    await page.goBack();
    await expect(page).toHaveURL(/state=Running/);
    await expect(cronWorkflowPage.row(running)).toBeVisible();
    await expect(cronWorkflowPage.row(suspended)).toBeHidden();
    await page.goForward();
    await page.goForward();
    await expect(page).toHaveURL(/state=Suspended/);
    await expect(cronWorkflowPage.row(running)).toBeHidden();
    await expect(cronWorkflowPage.row(suspended)).toBeVisible();
});
