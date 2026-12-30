import {fireEvent, render, screen} from '@testing-library/react';
import React from 'react';

import {NodeStatus, NodeType, Workflow} from '../../../shared/models';
import {WorkflowTimeline} from './workflow-timeline';

const node = (id: string, type: NodeType): NodeStatus =>
    ({id, name: `my-wf.${id}`, displayName: id, type, phase: 'Succeeded', startedAt: '2026-10-15T00:00:00Z', finishedAt: '2026-10-15T00:01:00Z'}) as NodeStatus;

function renderTimeline(...nodes: NodeStatus[]) {
    const nodeClicked = jest.fn();
    const workflow = {status: {phase: 'Succeeded', nodes: Object.fromEntries(nodes.map(n => [n.id, n]))}} as unknown as Workflow;
    render(<WorkflowTimeline workflow={workflow} selectedNodeId='' nodeClicked={nodeClicked} />);
    return nodeClicked;
}

describe('WorkflowTimeline', () => {
    it('shows pod and actor steps, not the nodes that group them', () => {
        renderTimeline(node('root', 'Steps'), node('build', 'Pod'), node('plan', 'Actor'));

        expect(screen.getByText('build')).toBeInTheDocument();
        expect(screen.getByText('plan')).toBeInTheDocument();
        expect(screen.queryByText('root')).not.toBeInTheDocument();
    });

    it('shows a workflow of actor steps only, whose steps can be selected', () => {
        const nodeClicked = renderTimeline(node('plan', 'Actor'));

        fireEvent.click(screen.getByText('plan'));
        expect(nodeClicked).toHaveBeenCalledWith(expect.objectContaining({id: 'plan'}));
    });
});
