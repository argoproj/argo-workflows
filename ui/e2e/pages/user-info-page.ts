import {Locator, Page} from '@playwright/test';

// Page object for the user info page (ui/src/userinfo/user-info.tsx), which
// lists whatever `GET api/v1/userinfo` returns as `<dl><dt>Title:</dt><dd>value</dd></dl>`
// pairs, omitting the fields the server left empty.
export class UserInfoPage {
    readonly heading: Locator;

    constructor(private readonly page: Page) {
        this.heading = page.getByRole('heading', {name: 'User Info'});
    }

    async goto(): Promise<void> {
        await this.page.goto('userinfo');
    }

    /**
     * The value of the field titled `title` (`Subject`, `Service Account`, ...).
     * Matched exactly, so `Service Account` does not also pick out
     * `Service Account Namespace`.
     */
    field(title: string): Locator {
        return this.page
            .locator('dl')
            .filter({has: this.page.locator('dt').getByText(`${title}:`, {exact: true})})
            .locator('dd');
    }
}
