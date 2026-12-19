import {render, screen} from '@testing-library/react';
import * as React from 'react';
import {MemoryRouter} from 'react-router-dom';

import {Condition, CronWorkflow} from '../shared/models';
import {CronWorkflowRow} from './cron-workflow-row';

function workflow(conditions?: Condition[], suspend = false, schedules = ['0 * * * *']): CronWorkflow {
    return {
        metadata: {
            name: 'my-cron-workflow',
            namespace: 'default'
        },
        spec: {
            schedules,
            suspend,
            workflowSpec: {}
        },
        status: conditions
            ? {
                  active: [],
                  conditions,
                  lastScheduledTime: null
              }
            : undefined
    };
}

function renderRow(cronWorkflow: CronWorkflow) {
    return render(
        <MemoryRouter>
            <CronWorkflowRow workflow={cronWorkflow} displayISOFormatCreation={false} displayISOFormatNextScheduled={false} />
        </MemoryRouter>
    );
}

describe('CronWorkflowRow', () => {
    let consoleError: jest.SpyInstance;

    beforeEach(() => {
        consoleError = jest.spyOn(console, 'error').mockImplementation(() => {});
    });

    afterEach(() => {
        const keyWarnings = consoleError.mock.calls.filter(args => args.some((arg: unknown) => typeof arg === 'string' && arg.includes('unique "key"')));
        consoleError.mockRestore();
        expect(keyWarnings).toHaveLength(0);
    });

    it('shows an error icon and condition message for an error condition', () => {
        const {container} = renderRow(
            workflow([
                {
                    type: 'SpecError',
                    status: 'True',
                    message: "template name 'missing' undefined"
                }
            ])
        );

        const error = screen.getByTitle("template name 'missing' undefined");
        expect(error.querySelector('.status-icon--error')).toBeInTheDocument();
        expect(container.querySelector('.fa-clock')).not.toBeInTheDocument();
    });

    it('shows the clock icon when there are no error conditions', () => {
        const {container} = renderRow(workflow());

        expect(container.querySelector('.fa-clock')).toBeInTheDocument();
        expect(container.querySelector('.status-icon--error')).not.toBeInTheDocument();
    });

    it('keeps the pause icon for a suspended workflow without errors', () => {
        const {container} = renderRow(workflow(undefined, true));

        expect(container.querySelector('.fa-pause')).toBeInTheDocument();
        expect(container.querySelector('.status-icon--error')).not.toBeInTheDocument();
    });

    it('renders each schedule with a unique key', () => {
        const {container} = renderRow(workflow(undefined, false, ['0 * * * *', '0 12 * * *']));

        expect(container.textContent).toContain('0 * * * *');
        expect(container.textContent).toContain('0 12 * * *');
    });
});
