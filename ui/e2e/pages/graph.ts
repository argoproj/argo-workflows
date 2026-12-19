import {Locator, Page} from '@playwright/test';

/** Escapes `value` for embedding in a RegExp; workflow names contain `.` and `-`. */
export function quote(value: string): string {
    return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/**
 * A node in a workflow graph (ui/src/shared/components/graph/graph-panel.tsx),
 * which both the details page and the graph widget draw. Each node is an SVG
 * group holding a `<title>` of `"<nodeId> (<label>)"` alongside the clickable
 * inner `g.node`. Anchoring on the bracketed label keeps this independent of
 * the generated node id and of the line-wrapping graph-panel applies to the
 * visible label.
 */
export function graphNode(page: Page, label: string): Locator {
    return nodeWithTitle(page, new RegExp(`\\(${quote(label)}\\)$`));
}

/**
 * The node whose graph id is `id`, for graphs whose labels are not unique: the
 * event-flow page labels an event source's node with just the event's name,
 * which other event sources can share, and the bindings page labels a
 * binding's node with its event selector.
 */
export function graphNodeWithId(page: Page, id: string): Locator {
    return nodeWithTitle(page, new RegExp(`^${quote(id)} \\(`));
}

function nodeWithTitle(page: Page, title: RegExp): Locator {
    return page
        .locator('.graph')
        .locator('svg > g > g')
        .filter({has: page.locator('title', {hasText: title})})
        .locator('g.node');
}
