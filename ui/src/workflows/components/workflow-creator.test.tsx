import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import * as React from 'react';

import {parse} from '../../shared/components/object-parser';
import {exampleWorkflow} from '../../shared/examples';
import {services} from '../../shared/services';
import {WorkflowCreator} from './workflow-creator';

jest.mock('../../shared/services', () => ({services: {workflowTemplate: {list: jest.fn()}, clusterWorkflowTemplate: {get: jest.fn()}, workflows: {create: jest.fn()}}}));
jest.mock('../../shared/components/suspense-monaco-editor');
jest.mock('../../shared/components/graph/graph-panel', () => ({GraphPanel: () => <div>Workflow graph</div>}));

const manifest = () => screen.getByRole('textbox', {name: 'Manifest'});
const tab = (name: string) => fireEvent.click(screen.getByText(name, {selector: 'a'}));

async function openClearedEditor() {
    (services.workflowTemplate.list as jest.Mock).mockResolvedValue({items: []});
    const onCreate = jest.fn();
    render(<WorkflowCreator namespace='argo' onCreate={onCreate} history={createMemoryHistory()} />);
    await waitFor(() => expect(services.workflowTemplate.list).toHaveBeenCalledWith('argo', []));
    fireEvent.click(screen.getByText('Edit using full workflow options'));
    fireEvent.change(manifest(), {target: {value: ''}});
    return onCreate;
}

beforeEach(() => {
    localStorage.clear();
    jest.clearAllMocks();
});

it('keeps a cleared manifest editable across tabs and displays a submission error', async () => {
    (services.workflows.create as jest.Mock).mockRejectedValue(new Error('workflow body not specified'));
    await openClearedEditor();
    tab('MetaData');
    expect(screen.getByText('Generate Name')).toBeVisible();
    tab('Graph');
    expect(screen.getByText(/Enter workflow metadata and spec/)).toBeVisible();
    tab('Manifest');
    expect(manifest()).toHaveValue('');
    fireEvent.click(screen.getByRole('button', {name: 'Create'}));
    expect(await screen.findByText('workflow body not specified')).toBeVisible();
    expect(services.workflows.create).toHaveBeenCalledWith(null, 'argo');
    expect(manifest()).toHaveValue('');
});

it('shows the graph and submits the replacement workflow after clearing the example', async () => {
    const workflow = exampleWorkflow('destination');
    (services.workflows.create as jest.Mock).mockResolvedValue(workflow);
    const onCreate = await openClearedEditor();
    fireEvent.change(manifest(), {target: {value: JSON.stringify(workflow)}});
    tab('Graph');
    expect(await screen.findByText('Workflow graph')).toBeVisible();
    fireEvent.click(screen.getByRole('button', {name: 'Create'}));
    await waitFor(() => expect(onCreate).toHaveBeenCalledWith(workflow));
    expect(services.workflows.create).toHaveBeenCalledWith(workflow, 'destination');
});

it('builds workflow parameters after typing an unfinished scalar', async () => {
    await openClearedEditor();
    fireEvent.change(manifest(), {target: {value: 'x'}});
    expect(screen.queryByRole('button', {name: '0'})).toBeNull();
    tab('Parameters');
    fireEvent.change(screen.getByPlaceholderText('Name...'), {target: {value: 'message'}});
    fireEvent.change(screen.getByPlaceholderText('Value...'), {target: {value: 'hello'}});
    fireEvent.keyPress(screen.getByPlaceholderText('Value...'), {key: 'Enter', charCode: 13});
    tab('Manifest');
    expect(parse((manifest() as HTMLTextAreaElement).value)).toEqual({spec: {arguments: {parameters: [{name: 'message', value: 'hello'}]}}});
});

it('previews a cluster workflow template before draft metadata is entered', async () => {
    (services.clusterWorkflowTemplate.get as jest.Mock).mockResolvedValue(exampleWorkflow('argo'));
    await openClearedEditor();
    fireEvent.change(manifest(), {target: {value: 'spec:\n  workflowTemplateRef: {name: shared, clusterScope: true}'}});
    tab('Graph');
    expect(await screen.findByText('Workflow graph')).toBeVisible();
    expect(services.clusterWorkflowTemplate.get).toHaveBeenCalledWith('shared');
});
