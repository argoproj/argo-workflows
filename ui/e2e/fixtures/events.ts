// Deterministic Argo Events manifests (EventSource, Sensor) and
// WorkflowEventBindings for tests. The test profiles install the argo-events
// CRDs but not its controller, so nothing here ever runs: these only need to be
// valid resources for the UI to list and draw.

import {base, TestResource} from './workflows';

/** The one event `calendarEventSource` defines, which `logSensor` depends on. */
export const CALENDAR_EVENT = 'e2e-interval';

/**
 * A calendar event source, the kind the UI's own example uses
 * (ui/src/shared/examples.ts), defining the single event `CALENDAR_EVENT`.
 */
export function calendarEventSource(generateName = 'e2e-eventsource-'): TestResource {
    return {...base(generateName), spec: {calendar: {[CALENDAR_EVENT]: {interval: '10s'}}}};
}

/** The name of `logSensor`'s only trigger. */
export const LOG_TRIGGER = 'e2e-log';

/**
 * A sensor that depends on `eventName` from `eventSource` and fires a log
 * trigger, which needs nothing beyond the sensor itself.
 */
export function logSensor(eventSource: string, eventName = CALENDAR_EVENT, generateName = 'e2e-sensor-'): TestResource {
    return {
        ...base(generateName),
        spec: {
            dependencies: [{name: 'e2e-dependency', eventSourceName: eventSource, eventName}],
            triggers: [{template: {name: LOG_TRIGGER, log: {}}}]
        }
    };
}

/** The event selector of `workflowEventBinding`, which the bindings page shows as its node's label. */
export const BINDING_SELECTOR = 'payload.message != ""';

/**
 * A WorkflowEventBinding that submits `workflowTemplate` for any event carrying
 * a message, passing it on as the template's `message` parameter.
 */
export function workflowEventBinding(workflowTemplate: string, generateName = 'e2e-binding-'): TestResource {
    return {
        ...base(generateName),
        spec: {
            event: {selector: BINDING_SELECTOR},
            submit: {
                workflowTemplateRef: {name: workflowTemplate},
                arguments: {parameters: [{name: 'message', valueFrom: {event: 'payload.message'}}]}
            }
        }
    };
}
