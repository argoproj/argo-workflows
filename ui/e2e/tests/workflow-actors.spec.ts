import {expect, test} from '../fixtures/test';
import {ACTOR_STEPS, completedActorWorkflow} from '../fixtures/workflows';

// Actor steps run in Agent Substrate, which the dev stack does not have, so
// these tests seed a workflow whose actor steps have already finished.

const {archived, unarchived} = ACTOR_STEPS;

test('shows actor steps in the graph, under their own node type', async ({api, workflowDetailsPage}) => {
    const name = await api.submitWorkflow(completedActorWorkflow());
    await api.waitForPhase(name, 'Succeeded');

    await workflowDetailsPage.goto(name);
    await expect(workflowDetailsPage.node(name)).toBeVisible();
    await expect(workflowDetailsPage.node(archived)).toBeVisible();
    await expect(workflowDetailsPage.node(unarchived)).toBeVisible();

    // The graph only draws the node types it lists, which it offers as filters.
    await workflowDetailsPage.toggleGraphFilter('Actor');
    await expect(workflowDetailsPage.node(archived)).toBeHidden();
    await expect(workflowDetailsPage.node(unarchived)).toBeHidden();
    await expect(workflowDetailsPage.node(name)).toBeVisible();
});

test('shows an actor step as one that runs in no pod', async ({api, workflowDetailsPage, workflowLogsPanel}) => {
    const name = await api.submitWorkflow(completedActorWorkflow());
    await api.waitForPhase(name, 'Succeeded');

    await workflowDetailsPage.goto(name);

    // Without archived logs there are no logs to offer.
    await workflowDetailsPage.openNode(unarchived);
    await expect(workflowDetailsPage.nodeAttribute('TYPE')).toHaveText('Actor');
    await expect(workflowDetailsPage.nodeAttribute('NAME')).toContainText(`${name}.${unarchived}`);
    await expect(workflowDetailsPage.nodeAttribute('POD NAME')).toHaveCount(0);
    await expect(workflowDetailsPage.nodeButton('LOGS')).toHaveCount(0);
    await expect(workflowDetailsPage.nodeButton('ARCHIVED LOGS')).toHaveCount(0);
    await expect(workflowDetailsPage.nodeButton('EVENTS')).toHaveCount(0);

    // With them, only those, of main.
    await workflowDetailsPage.openNode(archived);
    await expect(workflowDetailsPage.nodeAttribute('TYPE')).toHaveText('Actor');
    await expect(workflowDetailsPage.nodeAttribute('POD NAME')).toHaveCount(0);
    await expect(workflowDetailsPage.nodeButton('LOGS')).toHaveCount(0);
    await expect(workflowDetailsPage.nodeButton('EVENTS')).toHaveCount(0);
    await workflowDetailsPage.nodeButton('ARCHIVED LOGS').click();

    await expect(workflowLogsPanel.heading).toBeVisible();
    await expect(workflowLogsPanel.podInput).toHaveValue(`${archived} (actor step)`);
    await expect(workflowLogsPanel.containerInput).toHaveValue('main');
});

test('lists actor steps in the logs viewer, which explains a missing archive', async ({api, workflowDetailsPage, workflowLogsPanel}) => {
    const name = await api.submitWorkflow(completedActorWorkflow());
    await api.waitForPhase(name, 'Succeeded');

    await workflowDetailsPage.goto(name);
    await workflowDetailsPage.operation('Logs').click();
    await expect(workflowLogsPanel.heading).toBeVisible();

    // An actor step has no pod: it is listed as an actor step, and has only archived logs.
    await workflowLogsPanel.selectPod(`${unarchived} (actor step)`);
    await expect(workflowLogsPanel.podInput).toHaveValue(`${unarchived} (actor step)`);
    await expect(workflowLogsPanel.container.getByText('This actor step has no archived logs')).toBeVisible();
});
