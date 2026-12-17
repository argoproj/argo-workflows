import {expect, test} from '../fixtures/test';
import {APPROVAL_NODE, APPROVAL_PARAMETER, approvalWorkflow} from '../fixtures/workflows';

test('resumes a suspended node with its intermediate parameter from the details page', async ({api, confirmDialog, page, workflowDetailsPage}) => {
    const name = await api.submitWorkflow(approvalWorkflow());
    await api.waitForPhase(name, 'Running');

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.openNode(APPROVAL_NODE, {animated: true});
    await workflowDetailsPage.nodeInfo.getByRole('button', {name: 'RESUME'}).click();

    // The popup offers the node's input parameter, pre-filled with its default.
    const field = confirmDialog.container.locator('input.argo-field');
    await expect(field).toHaveValue('unset');
    await field.fill('approved by e2e');

    const changes: {path: string; body: any}[] = [];
    page.on('request', request => {
        if (request.method() === 'PUT') {
            changes.push({path: new URL(request.url()).pathname, body: request.postDataJSON()});
        }
    });
    await confirmDialog.ok.click();

    // The value reaches the next step only if it was set as the node's output
    // before or as it resumed.
    await api.waitForPhase(name, 'Succeeded');
    const release = Object.values((await api.getWorkflow(name)).status.nodes).find((n: any) => n.displayName === 'release') as any;
    expect(release.inputs.parameters.find((p: any) => p.name === APPROVAL_PARAMETER).value).toBe('approved by e2e');

    // One request does both, so it can't half-succeed.
    expect(changes).toHaveLength(1);
    expect(changes[0].path).toMatch(new RegExp(`/${name}/resume$`));
    expect(changes[0].body.outputParameters).toEqual({[APPROVAL_PARAMETER]: 'approved by e2e'});
});
