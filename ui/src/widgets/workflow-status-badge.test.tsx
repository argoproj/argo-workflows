import {render, screen, waitFor} from '@testing-library/react';
import React from 'react';
import {of} from 'rxjs';

import {services} from '../shared/services';
import {WorkflowStatusBadge} from './workflow-status-badge';

describe('WorkflowStatusBadge', () => {
    const workflow = {
        metadata: {name: 'my-wf', namespace: 'argo', creationTimestamp: '2026-12-15T00:00:00Z'},
        status: {phase: 'Succeeded'}
    };

    beforeEach(() => {
        jest.restoreAllMocks();
        const base = document.createElement('base');
        base.setAttribute('href', '/');
        document.head.appendChild(base);
    });

    afterEach(() => {
        document.querySelector('base')?.remove();
        window.history.replaceState({}, '', '/');
    });

    function renderBadge(search: string) {
        window.history.replaceState({}, '', '/widgets/workflow-status-badges/argo' + search);
        const history = {push: jest.fn()};
        render(<WorkflowStatusBadge {...({history, match: {params: {namespace: 'argo'}}} as any)} />);
        return history;
    }

    test.each([
        ['name', '?name=my-wf', {namespace: 'argo', name: 'my-wf', labels: [null]}],
        ['label', '?label=app%3Dmine', {namespace: 'argo', name: null, labels: ['app=mine']}]
    ])('watches the workflow picked by %s and shows its phase', async (_, search, query) => {
        const watch = jest.spyOn(services.workflows, 'watch').mockReturnValue(of({type: 'ADDED', object: workflow} as any));

        const history = renderBadge(search);

        await waitFor(() => expect(screen.getByText('my-wf')).toBeInTheDocument());
        expect(screen.getByText('succeeded')).toBeInTheDocument();
        expect(watch).toHaveBeenCalledWith(query);
        // the URL is already the one being viewed, so the first render must not push it again (#13995)
        expect(history.push).not.toHaveBeenCalled();
    });
});
