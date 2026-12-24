import {Locator, Page} from '@playwright/test';

// Page object for the API docs page (ui/src/api-docs/api-docs.tsx): download
// links to the OpenAPI spec and JSON schema the UI build copies into its assets.
export class ApiDocsPage {
    readonly swaggerLink: Locator;
    readonly jsonSchemaLink: Locator;

    constructor(private readonly page: Page) {
        this.swaggerLink = page.getByRole('link', {name: 'Open API / Swagger spec'});
        this.jsonSchemaLink = page.getByRole('link', {name: 'JSON schema'});
    }

    async goto(): Promise<void> {
        await this.page.goto('apidocs');
    }

    /**
     * Where `link` points, resolved the way the browser would resolve it. The
     * href is built with uiUrl(), so it carries the base href, and checking the
     * resolved URL catches a link that only works at the root.
     */
    async target(link: Locator): Promise<string> {
        const href = await link.getAttribute('href');
        if (!href) {
            throw new Error('download link has no href');
        }
        return new URL(href, this.page.url()).toString();
    }
}
