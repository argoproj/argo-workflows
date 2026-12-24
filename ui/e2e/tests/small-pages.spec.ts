import {NAMESPACE, resolveToken} from '../fixtures/auth';
import {expect, test} from '../fixtures/test';

// Pages with little behaviour of their own: each test opens one and checks the
// thing it exists to show. The `page` fixture also fails a test on any uncaught
// exception, so these double as crash checks.

/** The `sub` claim of the token the suite logs in with, `system:serviceaccount:<namespace>:<name>`. */
function tokenSubject(): string {
    return JSON.parse(Buffer.from(resolveToken().split('.')[1], 'base64url').toString()).sub;
}

test('user info shows the service account the token belongs to', async ({userInfoPage}) => {
    // Under --auth-mode=client the server has no OIDC claims to report: it reads
    // the claims of the Kubernetes service-account token itself, so the page
    // names the account the suite logged in as (argo-server unless ARGO_TOKEN
    // says otherwise), and shows no name, email or groups.
    const subject = tokenSubject();
    const [, , namespace, serviceAccount] = subject.split(':');

    await userInfoPage.goto();

    await expect(userInfoPage.heading).toBeVisible();
    await expect(userInfoPage.field('Subject')).toHaveText(subject);
    await expect(userInfoPage.field('Service Account')).toHaveText(serviceAccount);
    await expect(userInfoPage.field('Service Account Namespace')).toHaveText(namespace);
});

test('API docs links download the OpenAPI spec and JSON schema', async ({apiDocsPage, page}) => {
    await apiDocsPage.goto();

    // The links point at files the UI build copies into its assets, so they
    // only resolve if the bundle (and, under a base href, the prefix) is right.
    // A path that resolves to nothing still answers 200, with the app's
    // index.html, so the body has to be checked as well as the status.
    const fetchJson = async (url: string) => {
        const res = await page.request.get(url);
        expect(res.status(), url).toBe(200);
        expect(res.headers()['content-type'], url).toContain('application/json');
        return res.json();
    };

    const swagger = await fetchJson(await apiDocsPage.target(apiDocsPage.swaggerLink));
    expect(swagger.swagger).toBe('2.0');
    expect(swagger.info?.title).toBe('Argo Workflows API');

    const schema = await fetchJson(await apiDocsPage.target(apiDocsPage.jsonSchemaLink));
    expect(schema.$schema).toBeDefined();
    expect(schema.definitions).toHaveProperty(['io.argoproj.workflow.v1alpha1.Workflow']);
});

test('the old timeline page redirects to the workflow list', async ({page, workflowListPage}) => {
    await page.goto('timeline');

    // The list then rewrites the URL with its namespace and paging, so match
    // the path alone.
    await expect(page).toHaveURL(/\/workflows\b/);
    await expect(workflowListPage.submitButton).toBeVisible();
});

test('help links to the documentation, community and CLI releases', async ({page}) => {
    await page.goto('help');

    for (const [section, link] of [
        ['Documentation', 'Online Help'],
        ['Contact', 'Slack'],
        ['Argo CLI', 'Releases']
    ]) {
        await expect(page.getByRole('heading', {name: section, exact: true})).toBeVisible();
        await expect(page.getByRole('link', {name: link, exact: true})).toBeVisible();
    }
});

test('plugins explains how to list the installed executor plugins', async ({page}) => {
    await page.goto(`plugins/${NAMESPACE}`);

    await expect(page.getByText('kubectl get cm -l workflows.argoproj.io/configmap-type=ExecutorPlugin', {exact: true})).toBeVisible();
});
