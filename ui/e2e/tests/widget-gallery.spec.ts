import {BASE_URL, NAMESPACE} from '../fixtures/auth';
import {expect, test} from '../fixtures/test';
import {cronWorkflow, echoWorkflow, echoWorkflowTemplate} from '../fixtures/workflows';

const BASE_PATH = new URL(BASE_URL).pathname;

function expectedWidgetUrls(query: string): string[] {
    return [`${BASE_PATH}widgets/workflow-status-badges/${NAMESPACE}?${query}`, `${BASE_PATH}widgets/workflow-graphs/${NAMESPACE}?${query}`];
}

function assertWidgetUrls(urls: {iframes: string[]; previews: string[]}, query: string): void {
    const expected = expectedWidgetUrls(query);
    expect(urls.iframes).toEqual(expected);
    expect(urls.previews).toEqual(expected);
    for (const url of [...urls.iframes, ...urls.previews]) {
        expect(url).not.toContain('undefined');
    }
}

test('workflow Share panel builds name-only widget URLs', async ({api, widgetGalleryPanel, workflowDetailsPage}) => {
    const name = await api.submitWorkflow(echoWorkflow());
    await api.waitForPhase(name, 'Succeeded');

    await workflowDetailsPage.goto(name);
    await expect(workflowDetailsPage.node(name)).toBeVisible();
    await workflowDetailsPage.operation('Share').click();
    await expect(widgetGalleryPanel.heading).toBeVisible();

    assertWidgetUrls(await widgetGalleryPanel.widgetUrls(), `name=${encodeURIComponent(name)}`);
});

test('workflow template Share panel builds encoded label-only widget URLs', async ({api, widgetGalleryPanel, workflowTemplatePage}) => {
    const name = await api.createWorkflowTemplate(echoWorkflowTemplate());

    await workflowTemplatePage.goto(name);
    await workflowTemplatePage.openTab('Spec');
    await workflowTemplatePage.operation('Share').click();
    await expect(widgetGalleryPanel.heading).toBeVisible();

    assertWidgetUrls(await widgetGalleryPanel.widgetUrls(), `label=workflows.argoproj.io%2Fworkflow-template%3D${encodeURIComponent(name)}`);
});

test('cron workflow Share panel builds encoded label-only widget URLs', async ({api, cronWorkflowPage, widgetGalleryPanel}) => {
    const name = await api.createCronWorkflow(cronWorkflow());

    await cronWorkflowPage.goto(name);
    await expect(cronWorkflowPage.operation('Suspend')).toBeVisible();
    await cronWorkflowPage.operation('Share').click();
    await expect(widgetGalleryPanel.heading).toBeVisible();

    assertWidgetUrls(await widgetGalleryPanel.widgetUrls(), `label=workflows.argoproj.io%2Fcron-workflow%3D${encodeURIComponent(name)}`);
});
