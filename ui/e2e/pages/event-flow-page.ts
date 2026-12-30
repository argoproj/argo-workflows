import {Locator, Page} from '@playwright/test';

import {NAMESPACE} from '../fixtures/auth';
import {graphNode, graphNodeWithId} from './graph';

// Page object for the event-flow page (ui/src/event-flow), which draws the
// namespace's event sources, sensors and their triggers as one graph.
export class EventFlowPage {
    readonly panel: Locator;

    constructor(private readonly page: Page) {
        this.panel = page.locator('.sliding-panel--opened .sliding-panel__body');
    }

    async goto(): Promise<void> {
        await this.page.goto(`event-flow/${NAMESPACE}`);
    }

    /**
     * The node of one event of an event source. It is labelled with just the
     * event's name, which other event sources may share, so it is found by
     * its id (ui/src/event-flow/id.ts) instead.
     */
    eventNode(eventSource: string, event: string): Locator {
        return graphNodeWithId(this.page, `${NAMESPACE}/EventSource/${eventSource}/${event}`);
    }

    /** A sensor's node, which its (unique) name labels. */
    sensorNode(sensor: string): Locator {
        return graphNode(this.page, sensor);
    }

    /** The node of one of a sensor's triggers; trigger names are only unique within a sensor. */
    triggerNode(sensor: string, trigger: string): Locator {
        return graphNodeWithId(this.page, `${NAMESPACE}/Trigger/${sensor}/${trigger}`);
    }
}
