import {NAMESPACE} from '../fixtures/auth';
import {CALENDAR_EVENT, calendarEventSource, LOG_TRIGGER, logSensor} from '../fixtures/events';
import {expect, test} from '../fixtures/test';

// Without the argo-events controller no events flow, so this covers the graph
// the page draws from the resources themselves, not the live activity it
// overlays from their pods' logs.
test('draws an event source, the sensor depending on it and its trigger', async ({api, page, eventFlowPage}) => {
    const eventSource = await api.createEventSource(calendarEventSource());
    const sensor = await api.createSensor(logSensor(eventSource));

    await eventFlowPage.goto();
    await expect(eventFlowPage.eventNode(eventSource, CALENDAR_EVENT)).toBeVisible();
    await expect(eventFlowPage.sensorNode(sensor)).toBeVisible();
    await expect(eventFlowPage.triggerNode(sensor, LOG_TRIGGER)).toBeVisible();

    // Selecting a node opens it in the side panel, which links to its details page.
    await eventFlowPage.sensorNode(sensor).click();
    await expect(eventFlowPage.panel.getByRole('heading', {name: `Sensor/${sensor}`})).toBeVisible();
    await eventFlowPage.panel.getByRole('button', {name: 'Open/edit'}).click();
    await expect(page).toHaveURL(new RegExp(`/sensors/${NAMESPACE}/${sensor}$`));
});
