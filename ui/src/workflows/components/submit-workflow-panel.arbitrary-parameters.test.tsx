import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import {createMemoryHistory} from 'history';
import React from 'react';

import {KeyValueEditor} from '../../shared/components/editors/key-value-editor';
import {Context} from '../../shared/context';
import {Parameter, Template} from '../../shared/models';
import {services} from '../../shared/services';
import {SubmitWorkflowPanel} from './submit-workflow-panel';

function renderPanel(
    workflowParameters: Parameter[] = [],
    templates: Template[] = [],
    kind: 'ClusterWorkflowTemplate' | 'WorkflowTemplate' = 'WorkflowTemplate',
    search = '',
    entrypoint = ''
) {
    const navigation = {goto: jest.fn()};
    const submit = jest.spyOn(services.workflows, 'submit').mockResolvedValue({metadata: {namespace: 'argo', name: 'submitted-workflow'}} as any);

    render(
        <Context.Provider value={{navigation} as any}>
            <SubmitWorkflowPanel
                kind={kind}
                namespace='argo'
                name='example-template'
                entrypoint={entrypoint}
                templates={templates}
                workflowParameters={workflowParameters}
                history={createMemoryHistory({initialEntries: ['/' + search]})}
            />
        </Context.Provider>
    );

    return {navigation, submit};
}

function enterParameter(name: string, value: string) {
    fireEvent.change(screen.getByPlaceholderText('Name...'), {target: {value: name}});
    fireEvent.change(screen.getByPlaceholderText('Value...'), {target: {value}});
}

function addParameter(name: string, value: string) {
    enterParameter(name, value);
    fireEvent.click(screen.getByRole('button', {name: 'Add'}));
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
        enterParameter('', 'value');
        expect(screen.getByRole('button', {name: 'Add'})).toBeDisabled();
        fireEvent.keyDown(screen.getByPlaceholderText('Value...'), {key: 'Enter'});
        addParameter('empty-value', '');
        expect(screen.getByText('empty-value')).toBeInTheDocument();
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['empty-value=']}));
    });

    it('updates an existing name and removes a parameter before submission', () => {
        const {submit} = renderPanel();
        addParameter('report', 'first');
        addParameter('report', 'second');
        addParameter('remove-me', 'discard');
        fireEvent.click(screen.getByRole('button', {name: 'Remove remove-me'}));
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['report=second']}));
    });

    it.each(['bad name', 'foo.bar', 'café'])('shows the server validation error for "%s"', async name => {
        const {submit, navigation} = renderPanel();
        const message = `Server rejected parameter "${name}"`;
        submit.mockRejectedValueOnce({message: 'Bad Request', response: {body: {message}}});

        addParameter(name, 'a=b');
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));

        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: [`${name}=a=b`]}));
        expect(await screen.findByText(message, {exact: false})).toBeInTheDocument();
        expect(navigation.goto).not.toHaveBeenCalled();
    });

    it('blocks an equals sign in the parameter name and preserves it in the value', () => {
        const name = 'report=other';
        const {submit} = renderPanel();
        const button = screen.getByRole('button', {name: 'Submit'});
        addParameter(name, 'a=b');
        expect(button).toBeDisabled();
        expect(screen.getByRole('alert')).toHaveTextContent(name);
        fireEvent.click(button);
        expect(submit).not.toHaveBeenCalled();

        fireEvent.click(screen.getByRole('button', {name: `Remove ${name}`}));
        addParameter('a-B_9', 'a=b');
        fireEvent.click(button);
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['a-B_9=a=b']}));
    });

    it('rejects ambiguous parameter assignments, including after an entrypoint change', () => {
        const {submit} = renderPanel([{name: 'project', default: 'initial'}], [{name: 'main', inputs: {parameters: [{name: 'format', default: 'csv'}]}}]);
        const button = screen.getByRole('button', {name: 'Submit'});
        addParameter('project', 'ambiguous');
        expect(screen.getByRole('alert')).toHaveTextContent('already declared');
        expect(button).toBeDisabled();
        fireEvent.click(screen.getByRole('button', {name: 'Remove project'}));
        expect(button).toBeEnabled();

        addParameter('format', 'json');
        expect(button).toBeEnabled();
        fireEvent.click(document.querySelector('.select__value') as HTMLElement);
        fireEvent.click(screen.getByText('main'));
        expect(button).toBeDisabled();
        fireEvent.click(button);
        expect(submit).not.toHaveBeenCalled();
        fireEvent.click(screen.getByRole('button', {name: 'Remove format'}));
        expect(button).toBeEnabled();
    });

    const main: Template = {
        name: 'main',
        inputs: {
            parameters: [
                {name: 'format', default: 'csv'},
                {name: 'size', default: 'small'}
            ]
        }
    };

    for (const kind of ['WorkflowTemplate', 'ClusterWorkflowTemplate'] as const) {
        it.each(['', '?entrypoint=main', '?entrypoint=missing'])('blocks duplicate inputs on opening ' + kind + ' with "%s"', search => {
            const {submit} = renderPanel([], [main], kind, search, 'main');
            const button = screen.getByRole('button', {name: 'Submit'});
            addParameter('format', 'json');
            expect(button).toBeDisabled();
            expect(screen.getByRole('alert')).toHaveTextContent('already declared');
            fireEvent.click(screen.getByRole('button', {name: 'Remove format'}));
            fireEvent.change(screen.getByDisplayValue('csv'), {target: {value: 'json'}});
            fireEvent.click(button);
            const parameters = search === '?entrypoint=main' ? ['format=json', 'size=small'] : ['format=json'];
            expect(submit).toHaveBeenCalledWith(kind, 'example-template', 'argo', expect.objectContaining({entryPoint: 'main', parameters}));
        });
    }

    it('leaves untouched inputs of the default entrypoint to the server', () => {
        const {submit} = renderPanel([], [main], 'WorkflowTemplate', '', 'main');
        addParameter('custom', 'test');
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['custom=test']}));
    });

    it('allows clearing a default input without overriding workflow arguments', () => {
        const {submit} = renderPanel([{name: 'size', value: 'large'}], [main], 'WorkflowTemplate', '', 'main');
        expect(screen.queryByDisplayValue('small')).not.toBeInTheDocument();
        fireEvent.change(screen.getByDisplayValue('csv'), {target: {value: ''}});
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['size=large', 'format=']}));
    });

    it('uses the newly selected inputs without duplicating workflow arguments', () => {
        const other = {...main, name: 'other'};
        const {submit} = renderPanel([{name: 'size', value: 'large'}], [main, other], 'WorkflowTemplate', '', 'main');
        fireEvent.click(document.querySelector('.select__value') as HTMLElement);
        fireEvent.click(screen.getByText('other'));
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith(
            'WorkflowTemplate',
            'example-template',
            'argo',
            expect.objectContaining({entryPoint: 'other', parameters: ['size=large', 'format=csv']})
        );
    });

    it('restores implicit inputs when switching back to the default entrypoint', () => {
        const {submit} = renderPanel([], [main, {name: 'other'}], 'WorkflowTemplate', '?entrypoint=other', 'main');
        addParameter('format', 'json');
        fireEvent.click(document.querySelector('.select__value') as HTMLElement);
        fireEvent.click(screen.getByText('<default>'));
        const button = screen.getByRole('button', {name: 'Submit'});
        expect(button).toBeDisabled();
        fireEvent.click(screen.getByRole('button', {name: 'Remove format'}));
        fireEvent.click(button);
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({entryPoint: null, parameters: []}));
    });

    it('adds an empty value once on Enter and resets the input', () => {
        const {submit} = renderPanel();
        enterParameter('blank', '');
        fireEvent.keyDown(screen.getByPlaceholderText('Name...'), {key: 'Enter'});
        expect(screen.getByPlaceholderText('Name...')).toHaveValue('');
        fireEvent.click(screen.getByRole('button', {name: 'Submit'}));
        expect(submit).toHaveBeenCalledWith('WorkflowTemplate', 'example-template', 'argo', expect.objectContaining({parameters: ['blank=']}));
    });

    it('submits only added pairs and preserves the URL entrypoint, parameters and labels', () => {
        const {submit} = renderPanel(
            [{name: 'workflow', default: 'default'}],
            [{name: 'main', inputs: {parameters: [{name: 'input', default: 'default'}]}}],
            'WorkflowTemplate',
            '?entrypoint=main&parameters[workflow]=from-url&parameters[input]=arg&labels=team%3Ddemo'
        );
        addParameter('custom', 'a=b');
        enterParameter('uncommitted', 'draft');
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
    fireEvent.change(screen.getByPlaceholderText('Name...'), {target: {value: 'label'}});
    fireEvent.keyDown(screen.getByPlaceholderText('Name...'), {key: 'Enter'});
    expect(onChange).not.toHaveBeenCalled();
    fireEvent.change(screen.getByPlaceholderText('Value...'), {target: {value: 'new'}});
    fireEvent.click(screen.getByRole('button', {name: 'Add'}));
    expect(onChange).toHaveBeenCalledWith({hidden: 'original', label: 'new'});
});
