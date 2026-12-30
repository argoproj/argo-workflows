import {render} from '@testing-library/react';
import * as React from 'react';
import {MemoryRouter} from 'react-router-dom';

import {CronWorkflow} from '../shared/models';
import {CronWorkflowRow} from './cron-workflow-row';
import {CronWorkflowStatusViewer} from './cron-workflow-status-viewer';

const schedules = ['0 * * * *', '30 * * * *'];

function workflow(): CronWorkflow {
    return {
        metadata: {name: 'my-cron-workflow', namespace: 'default'},
        spec: {schedules, suspend: false, workflowSpec: {}},
        status: {active: [], conditions: [], lastScheduledTime: null}
    };
}

describe('CronWorkflow schedule keys', () => {
    it('renders each schedule row with stable React keys', () => {
        const error = jest.spyOn(console, 'error').mockImplementation(() => {});
        try {
            const wf = workflow();
            const row = render(
                <MemoryRouter>
                    <CronWorkflowRow workflow={wf} displayISOFormatCreation={false} displayISOFormatNextScheduled={false} />
                </MemoryRouter>
            );
            expect(row.container.textContent).toContain(schedules[0]);
            expect(row.container.textContent).toContain(schedules[1]);

            const viewer = render(<CronWorkflowStatusViewer spec={wf.spec} status={wf.status} />);
            expect(viewer.container.textContent).toContain(schedules[0]);
            expect(viewer.container.textContent).toContain(schedules[1]);

            const keyWarnings = error.mock.calls.filter(call => String(call[0]).includes('unique "key" prop'));
            expect(keyWarnings).toEqual([]);
        } finally {
            error.mockRestore();
        }
    });
});
