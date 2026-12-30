import {Locator, Page} from '@playwright/test';

import {NAMESPACE} from '../fixtures/auth';
import {graphNode} from './graph';

/** Which workflow a widget shows: the one named `name`, or the newest carrying `label` (`key=value`). */
export type WidgetQuery = {name: string} | {label: string};

function query(q: WidgetQuery): string {
    return new URLSearchParams(q).toString();
}

// The embeddable widgets (ui/src/widgets/) that the "Share" panels link to and
// show in iframes. They are routed outside the app's main layout, so these
// pages have no nav bar or toolbar, only the widget.

/** The status badge widget: the workflow's name beside its phase. */
export class StatusBadgeWidget {
    readonly name: Locator;
    readonly phase: Locator;

    constructor(private readonly page: Page) {
        const badge = page.locator('a.status-badge');
        this.name = badge.locator('.label');
        this.phase = badge.locator('.status');
    }

    async goto(q: WidgetQuery): Promise<void> {
        await this.page.goto(`widgets/workflow-status-badges/${NAMESPACE}?${query(q)}`);
    }
}

/** The graph widget: the workflow's node graph, as on its details page. */
export class WorkflowGraphWidget {
    constructor(private readonly page: Page) {}

    async goto(q: WidgetQuery): Promise<void> {
        await this.page.goto(`widgets/workflow-graphs/${NAMESPACE}?${query(q)}`);
    }

    /** A node in the graph; see graphNode. */
    node(label: string): Locator {
        return graphNode(this.page, label);
    }
}
