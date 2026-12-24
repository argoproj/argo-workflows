import type {NodeStatus, ResumeOpts, Workflow} from './models';

/** One thing holding a workflow up that a resume can release. */
export interface ResumeTarget {
    /** The ID of a waiting suspend node; unset for the workflow's own suspension. */
    nodeId?: string;
    label: string;
}

/**
 * What is holding `wf` up: its own suspension first, when it is suspended, then
 * each suspend node that is waiting. A node whose display name another waiting
 * node shares is labelled with its full name too, to tell them apart.
 */
export function resumeTargets(wf: Workflow): ResumeTarget[] {
    const targets: ResumeTarget[] = [];
    if (wf?.spec?.suspend || wf?.status?.suspended) {
        targets.push({label: 'Workflow suspension'});
    }
    const waiting = Object.values(wf?.status?.nodes || {}).filter(node => node.type === 'Suspend' && node.phase === 'Running');
    const displayName = (node: NodeStatus) => node.displayName || node.name;
    for (const node of waiting) {
        const repeated = waiting.filter(other => displayName(other) === displayName(node)).length > 1;
        targets.push({nodeId: node.id, label: repeated ? `${displayName(node)} (${node.name})` : displayName(node)});
    }
    return targets;
}

/**
 * What a resume dialog starts with ticked: the only thing holding the workflow
 * up, so that confirming stays one click, and nothing when there is a choice.
 */
export function defaultResumeSelection(targets: ResumeTarget[]): ResumeTarget[] {
    return targets.length === 1 ? targets : [];
}

/**
 * The resume requests that release `selected`, to be sent in order: one for each
 * suspend node, the last of which also lifts the workflow's suspension when that
 * is selected, so that a request failing part-way leaves the workflow suspended.
 */
export function resumeRequests(selected: ResumeTarget[]): ResumeOpts[] {
    const requests: ResumeOpts[] = selected.filter(target => target.nodeId).map(target => ({nodeFieldSelector: `id=${target.nodeId}`}));
    if (selected.some(target => !target.nodeId)) {
        if (requests.length === 0) {
            return [{workflow: true}];
        }
        requests[requests.length - 1].workflow = true;
    }
    return requests;
}
