import {NodeStatus} from '../../../shared/models';
import {WorkflowDag} from './workflow-dag';

type Node = Pick<NodeStatus, 'id' | 'type'> & {outboundNodes?: string[]};

function outboundNodes(nodes: {[id: string]: Node}, id: string): string[] {
    const dag = new WorkflowDag({workflowName: 'wf', nodes: nodes as {[id: string]: NodeStatus}});
    return (dag as unknown as {getOutboundNodes(id: string): string[]}).getOutboundNodes(id);
}

describe('WorkflowDag outbound nodes', () => {
    // The graph draws the onExit edge from the workflow's outbound nodes.
    test('a Pod, Actor or Skipped node is its own outbound node', () => {
        expect(outboundNodes({p: {id: 'p', type: 'Pod'}}, 'p')).toEqual(['p']);
        expect(outboundNodes({a: {id: 'a', type: 'Actor'}}, 'a')).toEqual(['a']);
        expect(outboundNodes({s: {id: 's', type: 'Skipped'}}, 's')).toEqual(['s']);
    });

    test('a Steps node has the outbound nodes recorded on it', () => {
        expect(outboundNodes({s: {id: 's', type: 'Steps', outboundNodes: ['a']}, a: {id: 'a', type: 'Actor'}}, 's')).toEqual(['a']);
    });

    test('an unknown node has none', () => {
        expect(outboundNodes({}, 'missing')).toEqual([]);
    });
});
