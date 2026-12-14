import {render, screen} from '@testing-library/react';
import React from 'react';

import {Workflow} from '../../shared/models';
import {WorkflowActorsPanel} from './workflow-actors-panel';

describe('WorkflowActorsPanel', () => {
    it("lists each actor with its key, state, scope, step count and last node's display name", () => {
        const workflow = {
            metadata: {name: 'my-wf', namespace: 'argo'},
            status: {
                nodes: {'my-wf-1': {id: 'my-wf-1', name: 'my-wf[1].join', displayName: 'join', type: 'Actor'}},
                actors: [
                    {name: 'abc123-repo', key: 'repo', scope: 'argo-default', state: 'Deleted', stepCount: 2, lastNodeID: 'my-wf-1'},
                    {name: 'abc123-own-my-wf-2', scope: 'argo-default', state: 'Running', stepCount: 1, lastNodeID: 'my-wf-2'},
                    {name: 'abc123-new', key: 'new', scope: 'argo-default', state: 'Creating'}
                ]
            }
        } as unknown as Workflow;

        const {container} = render(<WorkflowActorsPanel workflow={workflow} />);

        expect(screen.getByText('abc123-repo')).toBeInTheDocument();
        const lines = Array.from(container.querySelectorAll('.workflow-actors-panel__actor')).map(e => e.textContent);
        expect(lines).toEqual([
            'abc123-repo (key repo): Deleted in argo-default, 2 steps, last node join',
            'abc123-own-my-wf-2 (key -): Running in argo-default, 1 step, last node my-wf-2',
            'abc123-new (key new): Creating in argo-default, 0 steps, last node -'
        ]);
    });
});
