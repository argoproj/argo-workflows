import {expect, Locator, Page} from '@playwright/test';

// Page object for the Share side panel (ui/src/widgets/widget-gallery.tsx),
// opened from the Share toolbar button on workflow, workflow template and cron
// workflow details pages.
export class WidgetGalleryPanel {
    readonly container: Locator;
    readonly heading: Locator;
    readonly iframes: Locator;
    readonly previewLinks: Locator;

    constructor(page: Page) {
        this.container = page.locator('.sliding-panel--opened .sliding-panel__body');
        this.heading = this.container.getByRole('heading', {name: 'Widgets'});
        this.iframes = this.container.locator('iframe');
        this.previewLinks = this.container.getByRole('link', {name: 'Preview'});
    }

    /** The `src` attributes of both widget iframes and the `href` attributes of both Preview links. */
    async widgetUrls(): Promise<{iframes: string[]; previews: string[]}> {
        await expect(this.iframes).toHaveCount(2);
        await expect(this.previewLinks).toHaveCount(2);
        const iframes = await Promise.all([0, 1].map(i => this.iframes.nth(i).getAttribute('src')));
        const previews = await Promise.all([0, 1].map(i => this.previewLinks.nth(i).getAttribute('href')));
        return {
            iframes: iframes.map(url => {
                if (!url) {
                    throw new Error('widget iframe has no src');
                }
                return url;
            }),
            previews: previews.map(url => {
                if (!url) {
                    throw new Error('widget preview link has no href');
                }
                return url;
            })
        };
    }
}
