import * as React from 'react';

import {ActorStatus, Workflow} from '../../shared/models';

// WorkflowActorsPanel lists the workflow's actors (status.actors): name, key, state, scope, how many steps ran in it and
// the node that last used it. An actor with a key stays listed, Deleted, once the workflow completes; an actor without a
// key is dropped when its step ends, and its name stays on the step's node only.
export function WorkflowActorsPanel({workflow}: {workflow: Workflow}) {
    const lastNode = (actor: ActorStatus) => {
        const node = actor.lastNodeID && workflow.status.nodes?.[actor.lastNodeID];
        return (node && node.displayName) || actor.lastNodeID || '-';
    };
    return (
        <>
            {(workflow.status.actors || []).map(actor => (
                <div key={actor.name} className='workflow-actors-panel__actor' style={{lineHeight: '120%', marginBottom: '8px'}}>
                    <span className='workflow-actors-panel__name'>{actor.name}</span>
                    {` (key ${actor.key || '-'}): ${actor.state} in ${actor.scope}, ${actor.stepCount || 0} step${actor.stepCount === 1 ? '' : 's'}, last node ${lastNode(actor)}`}
                </div>
            ))}
        </>
    );
}
