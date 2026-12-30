import {NodeStatus, Workflow} from './models';
import {defaultResumeSelection, resumeRequests, resumeTargets} from './resume-targets';

const node = (id: string, displayName: string, extra: Partial<NodeStatus> = {}): NodeStatus =>
    ({id, name: `wf.${id}`, displayName, type: 'Suspend', phase: 'Running', ...extra}) as NodeStatus;

const workflow = (nodes: NodeStatus[], spec: {suspend?: boolean} = {}, status: {suspended?: boolean} = {}): Workflow =>
    ({
        metadata: {name: 'wf', namespace: 'argo'},
        spec,
        status: {phase: 'Running', nodes: Object.fromEntries(nodes.map(n => [n.id, n])), ...status}
    }) as unknown as Workflow;

const suspension = {label: 'Workflow suspension'};

describe('resumeTargets', () => {
    test('nothing holds a workflow that is neither suspended nor waiting at a suspend node', () => {
        expect(resumeTargets(workflow([node('a', 'build', {type: 'Pod'}), node('b', 'approve', {phase: 'Succeeded'})]))).toEqual([]);
        expect(resumeTargets(undefined)).toEqual([]);
        expect(resumeTargets({metadata: {}, spec: {suspend: false}} as Workflow)).toEqual([]);
    });

    test('a suspended workflow is held by its own suspension', () => {
        expect(resumeTargets(workflow([], {suspend: true}))).toEqual([suspension]);
        expect(resumeTargets(workflow([], {}, {suspended: true}))).toEqual([suspension]);
        expect(resumeTargets(workflow([], {suspend: true}, {suspended: true}))).toEqual([suspension]);
    });

    test('each waiting suspend node holds the workflow', () => {
        expect(resumeTargets(workflow([node('a', 'approve'), node('b', 'build', {type: 'Pod'}), node('c', 'sign-off')]))).toEqual([
            {nodeId: 'a', label: 'approve'},
            {nodeId: 'c', label: 'sign-off'}
        ]);
    });

    test("the workflow's suspension comes before its waiting nodes", () => {
        expect(resumeTargets(workflow([node('a', 'approve')], {suspend: true}))).toEqual([suspension, {nodeId: 'a', label: 'approve'}]);
    });

    test('waiting nodes that share a display name show their full names too', () => {
        expect(resumeTargets(workflow([node('a', 'approve'), node('b', 'approve'), node('c', 'sign-off'), node('d', 'approve', {phase: 'Succeeded'})]))).toEqual([
            {nodeId: 'a', label: 'approve (wf.a)'},
            {nodeId: 'b', label: 'approve (wf.b)'},
            {nodeId: 'c', label: 'sign-off'}
        ]);
    });

    test('a node without a display name shows its name', () => {
        expect(resumeTargets(workflow([node('a', undefined)]))).toEqual([{nodeId: 'a', label: 'wf.a'}]);
    });
});

describe('defaultResumeSelection', () => {
    const a = {nodeId: 'a', label: 'approve'};

    test('selects the only thing holding the workflow', () => {
        expect(defaultResumeSelection([suspension])).toEqual([suspension]);
        expect(defaultResumeSelection([a])).toEqual([a]);
    });

    test('selects nothing when there is a choice, or nothing to choose', () => {
        expect(defaultResumeSelection([suspension, a])).toEqual([]);
        expect(defaultResumeSelection([a, {nodeId: 'b', label: 'sign-off'}])).toEqual([]);
        expect(defaultResumeSelection([])).toEqual([]);
    });
});

describe('resumeRequests', () => {
    const a = {nodeId: 'a', label: 'approve'};
    const b = {nodeId: 'b', label: 'sign-off'};

    test('an empty selection sends nothing', () => {
        expect(resumeRequests([])).toEqual([]);
    });

    test("the workflow's suspension alone leaves suspend nodes waiting", () => {
        expect(resumeRequests([suspension])).toEqual([{workflow: true}]);
    });

    test('each selected node is resumed by its own request, in order', () => {
        expect(resumeRequests([a])).toEqual([{nodeFieldSelector: 'id=a'}]);
        expect(resumeRequests([a, b])).toEqual([{nodeFieldSelector: 'id=a'}, {nodeFieldSelector: 'id=b'}]);
    });

    test("the workflow's suspension is lifted by the last node's request", () => {
        expect(resumeRequests([suspension, a])).toEqual([{nodeFieldSelector: 'id=a', workflow: true}]);
        expect(resumeRequests([suspension, a, b])).toEqual([{nodeFieldSelector: 'id=a'}, {nodeFieldSelector: 'id=b', workflow: true}]);
    });

    test('no request is ever empty or selects every node', () => {
        for (const selected of [[suspension], [a], [a, b], [suspension, a, b]]) {
            for (const request of resumeRequests(selected)) {
                expect(request.workflow || request.nodeFieldSelector).toBeTruthy();
                expect(request).not.toHaveProperty('allNodes');
            }
        }
    });
});
