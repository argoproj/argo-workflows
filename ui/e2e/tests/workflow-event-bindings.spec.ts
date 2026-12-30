import {NAMESPACE} from '../fixtures/auth';
import {workflowEventBinding} from '../fixtures/events';
import {expect, test} from '../fixtures/test';
import {echoWorkflowTemplate} from '../fixtures/workflows';

// Submitting workflows from events (POST /api/v1/events/...) is API behaviour
// the Go e2e suite covers; this covers how the page draws the bindings.
test('draws a workflow event binding and the template it submits', async ({api, page, workflowEventBindingsPage}) => {
    const template = await api.createWorkflowTemplate(echoWorkflowTemplate());
    const binding = await api.createWorkflowEventBinding(workflowEventBinding(template));

    await workflowEventBindingsPage.goto();
    await expect(workflowEventBindingsPage.bindingNode(binding)).toBeVisible();
    await expect(workflowEventBindingsPage.templateNode(template)).toBeVisible();

    // Selecting the binding's node opens its manifest in the side panel, which
    // covers the graph until it is closed.
    await workflowEventBindingsPage.bindingNode(binding).click();
    await expect(workflowEventBindingsPage.panel).toContainText(`name: ${binding}`);
    await workflowEventBindingsPage.panel.press('Escape');
    await expect(workflowEventBindingsPage.panel).toBeHidden();

    // The template's node links to the template it submits.
    await workflowEventBindingsPage.templateNode(template).click();
    await expect(page).toHaveURL(new RegExp(`/workflow-templates/${NAMESPACE}/${template}$`));
});
