import {Page} from '@playwright/test';

import {ApiClient} from '../fixtures/api';
import {expect, test} from '../fixtures/test';
import {GATES, gatesWorkflow} from '../fixtures/workflows';

const SUSPENSION = 'Workflow suspension';
const GATE = 'approve';

/** Records the body of every resume request the page sends from here on. */
function recordResumes(page: Page): unknown[] {
    const bodies: unknown[] = [];
    page.on('request', request => {
        if (request.method() === 'PUT' && new URL(request.url()).pathname.endsWith('/resume')) {
            bodies.push(request.postDataJSON());
        }
    });
    return bodies;
}

/** Submits a workflow, lets it reach its one suspend node and then suspends the workflow itself, so two things hold it. */
async function suspendedAtGate(api: ApiClient): Promise<{name: string; gate: string}> {
    const name = await api.submitWorkflow(gatesWorkflow([GATE]));
    const nodes = await api.waitForSuspendNodes(name, [GATE]);
    await api.suspendWorkflow(name);
    return {name, gate: nodes[GATE]};
}

test('resumes the only suspend node holding a workflow in one click', async ({api, confirmDialog, page, workflowDetailsPage}) => {
    const name = await api.submitWorkflow(gatesWorkflow([GATE]));
    const nodes = await api.waitForSuspendNodes(name, [GATE]);
    const resumes = recordResumes(page);

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.operation('Resume').click();
    // With nothing to choose between, the one row is already ticked.
    await expect(confirmDialog.checkboxes).toHaveCount(1);
    await expect(confirmDialog.checkbox(GATE)).toBeChecked();
    await confirmDialog.ok.click();

    await api.waitForPhase(name, 'Succeeded');
    expect(resumes).toEqual([{nodeFieldSelector: `id=${nodes[GATE]}`}]);
});

test('resumes only the suspend nodes ticked in the resume dialog', async ({api, confirmDialog, page, workflowDetailsPage}) => {
    const [ticked, left] = GATES;
    const name = await api.submitWorkflow(gatesWorkflow());
    const nodes = await api.waitForSuspendNodes(name, GATES);
    const resumes = recordResumes(page);

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.operation('Resume').click();
    // The workflow itself is not suspended, so its nodes are the only rows, and
    // with a choice to make none is ticked: confirming now resumes nothing.
    await expect(confirmDialog.checkboxes).toHaveCount(2);
    await expect(confirmDialog.checkbox(ticked)).not.toBeChecked();
    await expect(confirmDialog.checkbox(left)).not.toBeChecked();
    await confirmDialog.ok.click();
    await expect(confirmDialog.container).toBeHidden();

    await workflowDetailsPage.operation('Resume').click();
    await confirmDialog.checkbox(ticked).check();
    await confirmDialog.ok.click();

    await expect.poll(async () => Object.keys(await api.waitingSuspendNodes(name))).toEqual([left]);
    // Nothing was sent for the empty selection, and nothing that names the other node.
    expect(resumes).toEqual([{nodeFieldSelector: `id=${nodes[ticked]}`}]);
});

test("lifts a workflow's suspension without resuming the suspend node it is waiting at", async ({api, confirmDialog, page, workflowDetailsPage}) => {
    const {name} = await suspendedAtGate(api);
    const resumes = recordResumes(page);

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.operation('Resume').click();
    await expect(confirmDialog.checkboxes).toHaveCount(2);
    await expect(confirmDialog.checkbox(SUSPENSION)).not.toBeChecked();
    await expect(confirmDialog.checkbox(GATE)).not.toBeChecked();
    await confirmDialog.checkbox(SUSPENSION).check();
    await confirmDialog.ok.click();

    await expect.poll(() => api.isSuspended(name)).toBe(false);
    expect(resumes).toEqual([{workflow: true}]);
    expect(Object.keys(await api.waitingSuspendNodes(name))).toEqual([GATE]);
});

test("lifts a workflow's suspension and resumes its suspend node in one request", async ({api, confirmDialog, page, workflowDetailsPage}) => {
    const {name, gate} = await suspendedAtGate(api);
    const resumes = recordResumes(page);

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.operation('Resume').click();
    await confirmDialog.checkbox(SUSPENSION).check();
    await confirmDialog.checkbox(GATE).check();
    await confirmDialog.ok.click();

    await api.waitForPhase(name, 'Succeeded');
    // One request does both, so the suspension is only lifted if the node resumed.
    expect(resumes).toEqual([{nodeFieldSelector: `id=${gate}`, workflow: true}]);
});

test('resuming from the workflows list leaves suspend nodes waiting', async ({api, confirmDialog, page, workflowListPage}) => {
    const {name} = await suspendedAtGate(api);
    const resumes = recordResumes(page);

    await workflowListPage.goto();
    await workflowListPage.filterByName(name);
    await workflowListPage.rowCheckbox(name).check();
    await workflowListPage.bulkAction('Resume').click();
    // The list never loads a workflow's nodes, so it says what it leaves alone.
    await expect(confirmDialog.container).toContainText('Suspend nodes keep waiting');
    await confirmDialog.ok.click();

    await expect.poll(() => api.isSuspended(name)).toBe(false);
    expect(resumes).toEqual([{workflow: true}]);
    expect(Object.keys(await api.waitingSuspendNodes(name))).toEqual([GATE]);
});
