import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import React from 'react';

import {KeyValueEditor} from '../../shared/components/editors/key-value-editor';
import {Context} from '../../shared/context';
import {Parameter, Template} from '../../shared/models';
import {services} from '../../shared/services';
import {SubmitWorkflowPanel} from './submit-workflow-panel';

function renderPanel(workflowParameters: Parameter[] = [], templates: Template[] = [], kind: 'ClusterWorkflowTemplate' | 'WorkflowTemplate' = 'WorkflowTemplate', search = '') {
    const navigation = {goto: jest.fn()};
    const submit = jest.spyOn(services.workflows, 'submit').mockResolvedValue({metadata: {namespace: 'argo', name: 'submitted-workflow'}} as any);

    render(
        <Context.Provider value={{navigation} as any}>
            <SubmitWorkflowPanel
                kind={kind}
                namespace='argo'
                name='example-template'
                entrypoint=''
                templates={templates}
                workflowParameters={workflowParameters}
                history={createMemoryHistory({initialEntries: ['/' + search]})}
            />
        </Context.Provider>
    );

    return {navigation, submit};
}

function enterParameter(name: string, value: string) {
    fireEvent.change(screen.getByLabelText('Parameter name'), {target: {value: name}});
    fireEvent.change(screen.getByLabelText('Parameter value'), {target: {value}});
}

function addParameter(name: string, value: string) {
    enterParameter(name, value);
    fireEvent.click(screen.getByRole('button', {name: 'Add a parameter'}));
}

afterEach(() => {
    jest.restoreAllMocks();
});

describe('SubmitWorkflowPanel arbitrary parameters', () => {
    it('keeps added parameters across entrypoint changes and appends them after declared parameters', async () => {
        const {navigation, submit} = renderPanel(
            [{name: 'workflow', default: 'workflow-value'}],
            [{name: 'main', inputs: {parameters: [{name: 'entrypoint', default: 'entrypoint-value'}]}}],
            'ClusterWorkflowTemplate'
        );
        addParameter('custom', 'a=b');
        fireEvent.click(document.querySelector('.select__value') as HTMLElement);
        fireEvent.click(screen.getByText('main'));
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));

        expect(submit).toHaveBeenCalledWith(
            'ClusterWorkflowTemplate',
            'example-template',
            'argo',
            expect.objectContaining({parameters: ['workflow=workflow-value', 'entrypoint=entrypoint-value', 'custom=a=b']})
        );
        await waitFor(() => expect(navigation.goto).toHaveBeenCalledWith('/workflows/argo/submitted-workflow'));
    });

    it('requires a name and accepts an empty value on a template without declared parameters', () => {
        const {submit} = renderPanel();
        expect(screen.getByText('No parameters')).toBeInTheDocument();
        expect(screen.getByRole('button', {name: 'Submit'})).toBeEnabled();
        enterParameter('', 'value');
        expect(screen.queryByText('No parameters')).not.toBeInTheDocument();
        expect(screen.getByText('Parameter name is required')).toBeInTheDocument();
        expect(screen.getByRole('button', {name: 'Add a parameter'})).toBeDisabled();
        expect(screen.getByRole('button', {name: 'Submit'})).toBeDisabled();
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).not.toHaveBeenCalled();

        addParameter('empty-value', '');
        expect(screen.getByText('empty-value')).toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['empty-value=']}));
    });

    it('removes just the selected row without collapsing repeated names or reordering numeric names', () => {
        const {submit} = renderPanel();
        addParameter('same', 'first');
        addParameter('same', 'discard');
        addParameter('2', 'second');
        addParameter('same', 'third');
        fireEvent.click(screen.getByRole('button', {name: 'Remove parameter 2 (same)'}));
        expect(screen.queryByText('discard')).not.toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['same=first', '2=second', 'same=third']}));
    });

    it('adds an empty value once on Enter and resets the input', () => {
        const {submit} = renderPanel();
        enterParameter('blank', '');
        fireEvent.keyDown(screen.getByLabelText('Parameter name'), {key: 'Enter'});
        expect(screen.getByLabelText('Parameter name')).toHaveValue('');
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['blank=']}));
    });

    it('includes the last typed pair on Submit and preserves the URL entrypoint, parameters and labels', () => {
        const {submit} = renderPanel(
            [{name: 'workflow', default: 'default'}],
            [{name: 'main', inputs: {parameters: [{name: 'input', default: 'default'}]}}],
            'WorkflowTemplate',
            '?entrypoint=main&parameters[workflow]=from-url&parameters[input]=arg&labels=team%3Ddemo'
        );
        enterParameter('custom', 'a=b');
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith(
            'WorkflowTemplate',
            'example-template',
            'argo',
            expect.objectContaining({entryPoint: 'main', labels: 'team=demo', parameters: ['workflow=from-url', 'input=arg', 'custom=a=b']})
        );
    });
});

it('keeps the existing non-empty value check and hidden keys for map editors', () => {
    const onChange = jest.fn();
    render(<KeyValueEditor keyValues={{hidden: 'original'}} hide={key => key === 'hidden'} onChange={onChange} />);
    expect(screen.queryByText('hidden')).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Name'), {target: {value: 'label'}});
    fireEvent.keyDown(screen.getByLabelText('Name'), {key: 'Enter'});
    expect(onChange).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText('Value'), {target: {value: 'new'}});
    fireEvent.click(screen.getByRole('button', {name: 'Add'}));
    expect(onChange).toHaveBeenCalledWith({hidden: 'original', label: 'new'});
});
