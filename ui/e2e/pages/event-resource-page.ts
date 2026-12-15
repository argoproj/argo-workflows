import {expect, Locator, Page} from '@playwright/test';

import {NAMESPACE} from '../fixtures/auth';

// The two Argo Events kinds the UI manages: each a list page with a create
// panel and a details page with the same manifest and metadata editor.
const KINDS = {
    eventSource: {path: 'event-sources', create: 'Create New EventSource'},
    sensor: {path: 'sensors', create: 'Create New Sensor'}
} as const;
export type EventResourceKind = keyof typeof KINDS;

// Page object for the list and details pages of event sources
// (ui/src/event-sources) or sensors (ui/src/sensors), which are built alike, so
// one object covers all four.
export class EventResourcePage {
    readonly toolbar: Locator;
    readonly panel: Locator;
    /** The list page's path, which every details path extends with the resource's name. */
    private readonly listPath: string;

    constructor(
        private readonly page: Page,
        private readonly kind: EventResourceKind
    ) {
        // The action menu row under the breadcrumbs; see WorkflowDetailsPage.
        this.toolbar = page.locator('.top-bar.row');
        this.panel = page.locator('.sliding-panel--opened .sliding-panel__body');
        this.listPath = `${KINDS[kind].path}/${NAMESPACE}`;
    }

    async gotoList(): Promise<void> {
        await this.page.goto(this.listPath);
    }

    async goto(name: string): Promise<void> {
        await this.page.goto(`${this.listPath}/${name}`);
    }

    /** The list row, which is itself a link to the details page, matched by that href. */
    row(name: string): Locator {
        return this.page.locator(`a[href$="/${this.listPath}/${name}"]`);
    }

    /** A toolbar action (the create action on the list; Update, Delete, Logs on details). */
    operation(title: string): Locator {
        return this.toolbar.getByRole('button', {name: title});
    }

    /** Switches the editor's tabs, in the create panel or on the details page. */
    async openTab(title: 'Manifest' | 'MetaData', scope: Locator | Page = this.page): Promise<void> {
        await scope.locator('.tabs__nav').getByText(title, {exact: true}).click();
    }

    /**
     * A field of the MetaData tab, by its label. MetadataEditor renders each
     * as a row of a label column and a value column, the value an input while
     * the resource is unsaved and plain text once it has been created.
     */
    metadataField(label: 'Name' | 'Generate Name' | 'Namespace', scope: Locator | Page = this.page): Locator {
        return scope
            .locator('.white-box__details-row')
            .filter({has: this.page.locator('.columns.small-4', {hasText: new RegExp(`^${label}$`)})})
            .locator('.columns.small-4')
            .nth(1);
    }

    /**
     * Creates the pre-filled example (ui/src/shared/examples.ts) from the list
     * page's create panel, swapping its fixed name for `generateName` in the
     * MetaData tab: the editor is Monaco, so tests must not type into it, and
     * a fixed name would collide between tests running in parallel.
     *
     * Returns the name the server generated, read from the create response
     * rather than the redirect that follows, so a test can register the
     * resource for teardown even if the redirect never happens.
     */
    async createExample(generateName: string): Promise<string> {
        await this.operation(KINDS[this.kind].create).click();
        await this.openTab('MetaData', this.panel);
        await this.metadataField('Name', this.panel).locator('input').fill('');
        await this.metadataField('Generate Name', this.panel).locator('input').fill(generateName);
        const created = this.page.waitForResponse(res => res.request().method() === 'POST' && res.url().endsWith(`/api/v1/${this.listPath}`));
        await this.panel.getByRole('button', {name: 'Create'}).click();
        const res = await created;
        expect(res.ok(), `create ${this.kind} failed: ${res.status()}`).toBeTruthy();
        return (await res.json()).metadata.name;
    }

    /** The name of the resource whose details are shown, which the server generated. */
    async currentName(): Promise<string> {
        const pattern = new RegExp(`/${this.listPath}/([^/?#]+)`);
        await expect(this.page).toHaveURL(pattern);
        const match = pattern.exec(this.page.url());
        if (!match) {
            throw new Error(`not on a ${this.kind} details page: ${this.page.url()}`);
        }
        return match[1];
    }
}
