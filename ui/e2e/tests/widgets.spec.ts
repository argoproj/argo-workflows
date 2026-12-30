import {ApiClient} from '../fixtures/api';
import {expect, test} from '../fixtures/test';
import {echoWorkflow, withLabels} from '../fixtures/workflows';
import type {WidgetQuery} from '../pages/widgets';

// The embeddable widgets the "Share" panels offer. A workflow's panel picks it
// by name; a workflow template's or cron workflow's by the label its workflows
// carry, showing the newest. Both are covered, each with a workflow labelled
// for this test alone, so no other workflow can match.

/** Seeds a succeeded workflow and returns its name and the query that picks it out `by` name or label. */
async function seed(api: ApiClient, by: 'name' | 'label'): Promise<{name: string; query: WidgetQuery}> {
    const value = Math.random().toString(36).slice(2, 10);
    const name = await api.submitWorkflow(withLabels(echoWorkflow(), {'e2e-widget': value}));
    await api.waitForPhase(name, 'Succeeded');
    return {name, query: by === 'name' ? {name} : {label: `e2e-widget=${value}`}};
}

for (const by of ['name', 'label'] as const) {
    test(`graph widget draws the workflow picked by ${by}`, async ({api, workflowGraphWidget}) => {
        const {name, query} = await seed(api, by);

        await workflowGraphWidget.goto(query);

        // A one-step workflow's graph is a single node, labelled with the workflow's name.
        await expect(workflowGraphWidget.node(name)).toBeVisible();
    });

    // The badge never starts its watch, so it shows "not found / unknown" for
    // ever. #13995 put a skip-the-first-run guard on the effect that starts the
    // watch rather than on the one that calls history.push (the graph widget
    // guards the latter), and the watch effect's dependencies never change, so
    // it never runs again: the page makes no api/v1/workflow-events request.
    test(`status badge shows the phase of the workflow picked by ${by}`, async ({api, statusBadgeWidget}) => {
        test.fixme(true, 'the status badge never starts its watch: https://github.com/argoproj/argo-workflows/issues/17983');
        const {name, query} = await seed(api, by);

        await statusBadgeWidget.goto(query);

        await expect(statusBadgeWidget.name).toHaveText(name);
        await expect(statusBadgeWidget.phase).toHaveText('succeeded');
    });
}
