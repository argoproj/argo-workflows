import {NAMESPACE} from '../fixtures/auth';
import {expect, test} from '../fixtures/test';

// Event sources and sensors share their list, create panel and details page,
// so the same journey runs against both. The argo-events controller is not
// installed, so nothing runs them; the UI only lists and edits the resources.
const KINDS = [
    {kind: 'event source', fixture: 'eventSource', generateName: 'e2e-eventsource-'},
    {kind: 'sensor', fixture: 'sensor', generateName: 'e2e-sensor-'}
] as const;

for (const {kind, fixture, generateName} of KINDS) {
    test(`creates the example ${kind} from the UI, lists it and shows its details`, async ({api, page, eventSourcePage, sensorPage}) => {
        const resourcePage = fixture === 'eventSource' ? eventSourcePage : sensorPage;
        // Creating from the UI, rather than seeding over the API, also checks
        // that the example the create panel offers is one the server accepts.
        await resourcePage.gotoList();
        await resourcePage.createExample(generateName);

        // The panel redirects to the new resource's details page, whose name the server generated.
        const name = await resourcePage.currentName();
        api.track(name, fixture);
        expect(name).toMatch(new RegExp(`^${generateName}`));

        await expect(page.locator('.top-bar__breadcrumbs-last-item')).toHaveText(name);
        // The MetaData tab renders from the fetched resource, not the URL, so
        // it proves the details loaded.
        await resourcePage.openTab('MetaData');
        await expect(resourcePage.metadataField('Name')).toHaveText(name);
        await expect(resourcePage.metadataField('Namespace')).toHaveText(NAMESPACE);

        await resourcePage.gotoList();
        await expect(resourcePage.row(name)).toContainText(name);
        await expect(resourcePage.row(name)).toContainText(NAMESPACE);
    });
}
