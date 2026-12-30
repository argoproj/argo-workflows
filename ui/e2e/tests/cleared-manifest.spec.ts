import {Page} from '@playwright/test';

import {expect, test} from '../fixtures/test';
import {echoWorkflowTemplate} from '../fixtures/workflows';

/** Replaces the whole Manifest editor (Monaco) text with what is typed, without leaving it empty in between. */
async function replaceManifest(page: Page, text: string): Promise<void> {
    await page.locator('.monaco-editor').first().click();
    await page.keyboard.press('ControlOrMeta+A');
    if (text) {
        await page.keyboard.type(text);
    } else {
        await page.keyboard.press('Delete');
    }
}

test('keeps a cleared workflow template manifest editable in the create panel', async ({page, workflowTemplatePage}) => {
    await workflowTemplatePage.gotoList();
    await workflowTemplatePage.operation('Create New Workflow Template').click();
    await replaceManifest(page, '');

    for (const tab of ['Spec', 'MetaData', 'Workflow MetaData'] as const) {
        await workflowTemplatePage.openTab(tab);
    }
    await workflowTemplatePage.openTab('Graph');
    await expect(page.getByText('Enter workflow metadata and spec in the Manifest tab to view the graph.')).toBeVisible();

    await workflowTemplatePage.openTab('Manifest');
    await replaceManifest(page, 'x');
    await workflowTemplatePage.openTab('Graph');
    await expect(page.getByText('Enter workflow metadata and spec in the Manifest tab to view the graph.')).toBeVisible();

    await workflowTemplatePage.openTab('Manifest');
    await replaceManifest(page, '');
    await workflowTemplatePage.panel.getByRole('button', {name: 'Create'}).click();
    await expect(page.getByText(/not found in the request body/)).toBeVisible();
});

test('keeps the manifest editor open on the details page for a draft that is not a mapping', async ({api, page, workflowTemplatePage}) => {
    const name = await api.createWorkflowTemplate(echoWorkflowTemplate());
    await workflowTemplatePage.goto(name);
    await workflowTemplatePage.openTab('Manifest');
    await replaceManifest(page, 'x');

    await expect(page.locator('.monaco-editor').first()).toBeVisible();
    await workflowTemplatePage.openTab('MetaData');
    await workflowTemplatePage.openTab('Manifest');
    await expect(page.locator('.monaco-editor').first()).toContainText('x');
});
