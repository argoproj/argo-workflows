import {Locator, Page} from '@playwright/test';

import {NAMESPACE} from '../fixtures/auth';
import {graphNode, graphNodeWithId} from './graph';

// Page object for the workflow event bindings page
// (ui/src/workflow-event-bindings), which draws each binding as an edge from
// its event to the template it submits.
export class WorkflowEventBindingsPage {
    readonly panel: Locator;

    constructor(private readonly page: Page) {
        this.panel = page.locator('.sliding-panel--opened .sliding-panel__body');
    }

    async goto(): Promise<void> {
        await this.page.goto(`workflow-event-bindings/${NAMESPACE}`);
    }

    /**
     * A binding's node. It is labelled with the binding's event selector,
     * which other bindings may share, so it is found by its id
     * (ui/src/workflow-event-bindings/id.ts) instead.
     */
    bindingNode(binding: string): Locator {
        return graphNodeWithId(this.page, `WorkflowEventBinding/${NAMESPACE}/${binding}`);
    }

    /** The node of the template a binding submits, which the template's (unique) name labels. */
    templateNode(template: string): Locator {
        return graphNode(this.page, template);
    }
}
