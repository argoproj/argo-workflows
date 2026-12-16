import {expect, test} from '../fixtures/test';
import {APPROVAL_NODE, APPROVAL_PARAMETER, approvalWorkflow} from '../fixtures/workflows';

test('resumes a suspended node with its intermediate parameter from the details page', async ({api, confirmDialog, workflowDetailsPage}) => {
    const name = await api.submitWorkflow(approvalWorkflow());
    await api.waitForPhase(name, 'Running');

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.openNode(APPROVAL_NODE, {animated: true});
    await workflowDetailsPage.nodeInfo.getByRole('button', {name: 'RESUME'}).click();

    // The popup offers the node's input parameter, pre-filled with its default.
    const field = confirmDialog.container.locator('input.argo-field');
    await expect(field).toHaveValue('unset');
    await field.fill('approved by e2e');
    await confirmDialog.ok.click();

    // The value reaches the next step only if it was set as the node's output
    // in the same request that resumed it.
    await api.waitForPhase(name, 'Succeeded');
    const release = Object.values((await api.getWorkflow(name)).status.nodes).find((n: any) => n.displayName === 'release') as any;
    expect(release.inputs.parameters.find((p: any) => p.name === APPROVAL_PARAMETER).value).toBe('approved by e2e');
});
