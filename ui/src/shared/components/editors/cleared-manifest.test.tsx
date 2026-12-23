import {fireEvent, render, screen} from '@testing-library/react';
import * as React from 'react';

import {ClusterWorkflowTemplateCreator} from '../../../cluster-workflow-templates/cluster-workflow-template-creator';
import {CronWorkflowCreator} from '../../../cron-workflows/cron-workflow-creator';
import {EventSourceCreator} from '../../../event-sources/event-source-creator';
import {SensorCreator} from '../../../sensors/sensor-creator';
import {WorkflowTemplateCreator} from '../../../workflow-templates/workflow-template-creator';
import {services} from '../../services';
import {parse} from '../object-parser';

jest.mock('../../services', () => ({
    services: {
        workflowTemplate: {create: jest.fn()},
        clusterWorkflowTemplate: {create: jest.fn()},
        cronWorkflows: {create: jest.fn()},
        sensor: {create: jest.fn()},
        eventSource: {create: jest.fn()}
    }
}));
jest.mock('../suspense-monaco-editor');

const manifest = () => screen.getByRole('textbox', {name: 'Manifest'}) as HTMLTextAreaElement;
const tab = (name: string) => fireEvent.click(screen.getByText(name, {selector: 'a'}));
const graphNotice = /Enter workflow metadata and spec/;

// Each creation form, the tabs it shows, and how its Create call is made with a cleared manifest.
const forms = [
    {
        name: 'WorkflowTemplate',
        form: () => <WorkflowTemplateCreator namespace='argo' onCreate={jest.fn()} />,
        create: () => services.workflowTemplate.create,
        args: [null, 'argo'],
        tabs: ['Spec', 'MetaData', 'Workflow MetaData', 'Graph']
    },
    {
        name: 'ClusterWorkflowTemplate',
        form: () => <ClusterWorkflowTemplateCreator onCreate={jest.fn()} />,
        create: () => services.clusterWorkflowTemplate.create,
        args: [null],
        tabs: ['Spec', 'MetaData', 'Workflow MetaData', 'Graph']
    },
    {
        name: 'CronWorkflow',
        form: () => <CronWorkflowCreator namespace='argo' onCreate={jest.fn()} />,
        create: () => services.cronWorkflows.create,
        args: [null, 'argo'],
        tabs: ['Cron', 'MetaData', 'Workflow', 'Workflow MetaData', 'Graph']
    },
    {
        name: 'Sensor',
        form: () => <SensorCreator namespace='argo' onCreate={jest.fn()} />,
        create: () => services.sensor.create,
        args: [null, 'argo'],
        tabs: ['MetaData']
    },
    {
        name: 'EventSource',
        form: () => <EventSourceCreator namespace='argo' onCreate={jest.fn()} />,
        create: () => services.eventSource.create,
        args: [null, 'argo'],
        tabs: ['MetaData']
    }
];

beforeEach(() => {
    localStorage.clear();
    jest.clearAllMocks();
});

describe.each(forms)('$name creator', ({form, create, args, tabs}) => {
    it('keeps a cleared manifest editable across tabs and shows the server error on Create', async () => {
        (create() as jest.Mock).mockRejectedValue(new Error('body not specified'));
        render(form());
        fireEvent.change(manifest(), {target: {value: ''}});
        for (const name of tabs) {
            tab(name);
        }
        if (tabs.includes('Graph')) {
            expect(screen.getByText(graphNotice)).toBeVisible();
        }
        tab('Manifest');
        expect(manifest()).toHaveValue('');
        fireEvent.click(screen.getByRole('button', {name: 'Create'}));
        expect(await screen.findByText('body not specified')).toBeVisible();
        expect(create()).toHaveBeenCalledWith(...args);
        expect(manifest()).toHaveValue('');
    });

    it.each(['x', '- a'])('treats a draft that is not a mapping (%p) as empty', text => {
        render(form());
        fireEvent.change(manifest(), {target: {value: text}});
        expect(screen.queryByRole('button', {name: '0'})).toBeNull();
        tab('MetaData');
        fireEvent.change(screen.getAllByRole('textbox')[0], {target: {value: 'my-name'}});
        tab('Manifest');
        expect(parse(manifest().value)).toEqual({metadata: {name: 'my-name'}});
    });

    it('treats an unfinished metadata field as empty', () => {
        render(form());
        fireEvent.change(manifest(), {target: {value: 'metadata:'}});
        tab('MetaData');
        fireEvent.change(screen.getAllByRole('textbox')[0], {target: {value: 'my-name'}});
        tab('Manifest');
        expect(parse(manifest().value)).toEqual({metadata: {name: 'my-name'}});
    });
});

it.each([
    {
        name: 'WorkflowTemplate',
        form: () => <WorkflowTemplateCreator namespace='argo' onCreate={jest.fn()} />,
        tab: 'Spec',
        want: {spec: {arguments: {parameters: [{name: 'p', value: 'v'}]}}}
    },
    {
        name: 'CronWorkflow',
        form: () => <CronWorkflowCreator namespace='argo' onCreate={jest.fn()} />,
        tab: 'Workflow',
        want: {spec: {workflowSpec: {arguments: {parameters: [{name: 'p', value: 'v'}]}}}}
    }
])('$name adds a parameter to a cleared manifest', ({form, tab: tabName, want}) => {
    render(form());
    fireEvent.change(manifest(), {target: {value: ''}});
    tab(tabName);
    fireEvent.change(screen.getAllByPlaceholderText('Name...')[0], {target: {value: 'p'}});
    fireEvent.change(screen.getAllByPlaceholderText('Value...')[0], {target: {value: 'v'}});
    fireEvent.click(screen.getAllByRole('button').find(b => b.querySelector('.fa-plus-circle')));
    tab('Manifest');
    expect(parse(manifest().value)).toEqual(want);
});

it('does not crash the graph when the spec is not a mapping', () => {
    render(<WorkflowTemplateCreator namespace='argo' onCreate={jest.fn()} />);
    fireEvent.change(manifest(), {target: {value: 'metadata: {name: t}\nspec: x'}});
    tab('Graph');
    expect(screen.getByText(graphNotice)).toBeVisible();
    tab('Manifest');
    expect(manifest()).toHaveValue('metadata: {name: t}\nspec: x');
});
