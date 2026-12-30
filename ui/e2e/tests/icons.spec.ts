import {expect, test} from '../fixtures/test';

// An icon whose font is missing still takes up space, so it counts as visible
// while rendering as an empty box (argoproj/argo-workflows#17986). Check that the
// font its glyph asks for has been loaded.
test('renders icons with a loaded Font Awesome font', async ({page, workflowListPage}) => {
    await workflowListPage.goto();
    const icon = workflowListPage.submitButton.locator('i');
    await expect(icon).toBeVisible();
    await expect(icon).toHaveCSS('font-family', /Font Awesome/);

    const loadedFonts = () =>
        page.evaluate(() => {
            const loaded: string[] = [];
            document.fonts.forEach(font => {
                if (font.status === 'loaded') {
                    loaded.push(`${font.family.replace(/"/g, '')} ${font.weight}`);
                }
            });
            return loaded;
        });
    const glyphFont = await icon.evaluate(element => {
        const {fontFamily, fontWeight} = getComputedStyle(element, '::before');
        return `${fontFamily.split(',')[0].replace(/"/g, '')} ${fontWeight}`;
    });
    await expect.poll(loadedFonts).toContain(glyphFont);
});
