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
    return page
        .locator('.graph')
        .locator('svg > g > g')
        .filter({has: page.locator('title', {hasText: new RegExp(`\\(${quote(label)}\\)$`)})})
        .locator('g.node');
}
