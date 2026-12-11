import {expect, test} from '../fixtures/test';
import {echoWorkflow} from '../fixtures/workflows';

test('lists submitted workflows, filters by name, and opens details', async ({api, page, workflowListPage}) => {
    // Seed two workflows and wait for terminal state so the list is not racing the controller.
    const [wanted, other] = await Promise.all([api.submitWorkflow(echoWorkflow('hello e2e')), api.submitWorkflow(echoWorkflow('other e2e'))]);
    await Promise.all([api.waitForPhase(wanted, 'Succeeded'), api.waitForPhase(other, 'Succeeded')]);

    await workflowListPage.goto();

    // Both rows render, each with a phase icon.
    await expect(workflowListPage.row(wanted)).toBeVisible();
    await expect(workflowListPage.row(other)).toBeVisible();
    await expect(workflowListPage.rowStatusIcon(wanted)).toBeVisible();

    // Name filter narrows the list to the matching workflow.
    await workflowListPage.filterByName(wanted);
    await expect(workflowListPage.row(wanted)).toBeVisible();
    await expect(workflowListPage.row(other)).toBeHidden();

    // Clicking the row navigates to its details page.
    await workflowListPage.openWorkflow(wanted);
    await expect(page).toHaveURL(new RegExp(`/workflows/${api.namespace}/${wanted}`));
});

// remark-gfm 4 needs react-markdown 9 or later: with react-markdown 8, any GFM
// table threw and the error panel replaced the page (argoproj/argo-workflows#17948).
// The row itself flattens the description to one line, so the table only
// renders in the drawer.
test('renders a Markdown table in a workflow description', async ({api, workflowListPage}) => {
    const workflow = echoWorkflow('markdown e2e');
    workflow.metadata.annotations = {'workflows.argoproj.io/description': '| a | b |\n|---|---|\n| 1 | 2 |'};
    const name = await api.submitWorkflow(workflow);
    await api.waitForPhase(name, 'Succeeded');

    await workflowListPage.goto();
    await workflowListPage.toggleDrawer(name);

    await expect(workflowListPage.drawer(name).getByRole('cell', {name: '2'})).toBeVisible();
});
