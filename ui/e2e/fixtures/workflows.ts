// Minimal, deterministic workflow (and workflow template and cron workflow)
// manifests for tests. Kept as typed builders
// (rather than YAML files) so they are dependency-free and refactor-safe.
// All use argosay, the lightweight image the Go e2e suite relies on.

import {randomUUID} from 'crypto';

import {NAMESPACE} from './auth';

export const TEST_LABEL = 'workflows.argoproj.io/test';

export interface TestResource {
    metadata: {generateName?: string; name?: string; namespace?: string; labels?: Record<string, string>; annotations?: Record<string, string>};
    spec: unknown;
    status?: unknown;
}

function base(generateName: string): Pick<TestResource, 'metadata'> {
    return {metadata: {generateName, namespace: NAMESPACE, labels: {[TEST_LABEL]: 'true'}}};
}

const ARGOSAY = 'argoproj/argosay:v2';

/** The spec of a single-container workflow running `argosay <args>`. */
function oneStepSpec(args: string[]) {
    return {
        entrypoint: 'main',
        templates: [{name: 'main', container: {image: ARGOSAY, args}}]
    };
}

/** A single-container workflow running `argosay <args>`. */
function oneStep(generateName: string, args: string[]): TestResource {
    return {...base(generateName), spec: oneStepSpec(args)};
}

/** A workflow that echoes `message` and succeeds within a few seconds. */
export function echoWorkflow(message = 'hello e2e', generateName = 'e2e-smoke-'): TestResource {
    return oneStep(generateName, ['echo', message]);
}

/** A workflow whose only step exits non-zero, so it settles in `Failed`. */
export function failingWorkflow(generateName = 'e2e-fail-'): TestResource {
    return oneStep(generateName, ['exit', '1']);
}

/** A workflow that stays `Running` for `seconds`, for tests that act on a live workflow. */
export function sleepWorkflow(seconds = 60, generateName = 'e2e-sleep-'): TestResource {
    return oneStep(generateName, ['sleep', String(seconds)]);
}

/** The task names in `dagWorkflow`, which double as its graph node labels. */
export const DAG_TASKS = ['generate', 'process-a', 'process-b'];

/** A DAG that fans `generate` out into two parallel tasks and succeeds. */
export function dagWorkflow(generateName = 'e2e-dag-'): TestResource {
    const [generate, ...processors] = DAG_TASKS;
    return {
        ...base(generateName),
        spec: {
            entrypoint: 'main',
            templates: [
                {
                    name: 'main',
                    dag: {
                        tasks: [{name: generate, template: 'echo'}, ...processors.map(name => ({name, template: 'echo', dependencies: [generate]}))]
                    }
                },
                {name: 'echo', container: {image: ARGOSAY, args: ['echo', 'hello e2e']}}
            ]
        }
    };
}

/**
 * The actor steps of `completedActorWorkflow`, which double as their graph node
 * labels: `archived` finished with main's logs archived, `unarchived` without.
 */
export const ACTOR_STEPS = {archived: 'archived', unarchived: 'unarchived'};

/**
 * A DAG workflow whose two tasks ran in actors, created already completed.
 * Running one needs Agent Substrate, which the dev stack does not have. The
 * controller leaves a workflow labelled completed alone, apart from archiving
 * it, and the Argo Server skips the checks that need an actor runtime.
 */
export function completedActorWorkflow(): TestResource {
    // The graph starts from the node whose ID is the workflow's name, so the name cannot be left to the server.
    const name = `e2e-actor-${randomUUID().slice(0, 8)}`;
    // It ends now, because the controller's retention policy deletes the workflows that ended longest ago.
    const now = new Date().toISOString();
    const ended = {phase: 'Succeeded', startedAt: now, finishedAt: now};
    const actorNode = (id: string, task: string, outputs?: unknown) => ({
        ...ended,
        id,
        name: `${name}.${task}`,
        displayName: task,
        type: 'Actor',
        templateName: 'act',
        templateScope: `local/${name}`,
        boundaryID: name,
        actorTask: {actorName: `${name}-${task}`, dispatchedAt: now},
        ...(outputs ? {outputs} : {})
    });
    const archivedID = `${name}-1111111111`;
    const unarchivedID = `${name}-2222222222`;
    const tasks = Object.values(ACTOR_STEPS);
    return {
        metadata: {
            name,
            namespace: NAMESPACE,
            labels: {
                [TEST_LABEL]: 'true',
                'workflows.argoproj.io/completed': 'true',
                'workflows.argoproj.io/phase': 'Succeeded',
                'workflows.argoproj.io/workflow-archiving-status': 'Pending'
            }
        },
        spec: {
            entrypoint: 'main',
            templates: [
                {name: 'main', dag: {tasks: tasks.map(task => ({name: task, template: 'act'}))}},
                {name: 'act', actor: {image: `${ARGOSAY}@sha256:${'0'.repeat(64)}`, command: ['/argosay']}}
            ]
        },
        status: {
            ...ended,
            progress: '2/2',
            nodes: {
                [name]: {
                    ...ended,
                    id: name,
                    name,
                    displayName: name,
                    type: 'DAG',
                    templateName: 'main',
                    templateScope: `local/${name}`,
                    children: [archivedID, unarchivedID],
                    outboundNodes: [archivedID, unarchivedID]
                },
                [archivedID]: actorNode(archivedID, ACTOR_STEPS.archived, {
                    artifacts: [{name: 'main-logs', s3: {key: `${name}/${archivedID}/main.log`}}]
                }),
                [unarchivedID]: actorNode(unarchivedID, ACTOR_STEPS.unarchived)
            }
        }
    };
}

/** The `message` parameter's default in `echoWorkflowTemplate`. */
export const TEMPLATE_MESSAGE = 'hello e2e template';

/**
 * A WorkflowTemplate whose workflows echo their `message` parameter and succeed,
 * or, when `clusterScoped`, the same as a ClusterWorkflowTemplate.
 */
export function echoWorkflowTemplate(clusterScoped = false, generateName = 'e2e-template-'): TestResource {
    const {metadata} = base(generateName);
    if (clusterScoped) {
        delete metadata.namespace;
    }
    return {
        metadata,
        spec: {
            ...oneStepSpec(['echo', '{{workflow.parameters.message}}']),
            arguments: {parameters: [{name: 'message', value: TEMPLATE_MESSAGE}]}
        }
    };
}

/**
 * A cron workflow running `echoWorkflow`'s step. The default schedule (midnight
 * on 1 January) is valid but never due mid-test, so it spawns no workflows.
 */
export function cronWorkflow(schedule = '0 0 1 1 *', generateName = 'e2e-cron-'): TestResource {
    return {...base(generateName), spec: {schedules: [schedule], workflowSpec: oneStepSpec(['echo', 'hello e2e'])}};
}

/** `resource` with `labels` added to its own (a test's private label, say). */
export function withLabels(resource: TestResource, labels: Record<string, string>): TestResource {
    return {...resource, metadata: {...resource.metadata, labels: {...resource.metadata.labels, ...labels}}};
}

/** The node name, and its intermediate parameter, of `approvalWorkflow`'s suspend step. */
export const APPROVAL_NODE = 'approve';
export const APPROVAL_PARAMETER = 'message';

/**
 * A workflow that suspends at `approve` for an intermediate parameter (an input
 * the UI offers when resuming, supplied back as the node's output) and then
 * echoes it in `release`.
 */
export function approvalWorkflow(generateName = 'e2e-approval-'): TestResource {
    const param = APPROVAL_PARAMETER;
    return {
        ...base(generateName),
        spec: {
            entrypoint: 'main',
            templates: [
                {
                    name: 'main',
                    steps: [
                        [{name: APPROVAL_NODE, template: 'approve'}],
                        [
                            {
                                name: 'release',
                                template: 'release',
                                arguments: {parameters: [{name: param, value: `{{steps.${APPROVAL_NODE}.outputs.parameters.${param}}}`}]}
                            }
                        ]
                    ]
                },
                {
                    name: 'approve',
                    suspend: {},
                    inputs: {parameters: [{name: param, default: 'unset'}]},
                    outputs: {parameters: [{name: param, valueFrom: {supplied: {}}}]}
                },
                {name: 'release', inputs: {parameters: [{name: param}]}, container: {image: ARGOSAY, args: ['echo', `{{inputs.parameters.${param}}}`]}}
            ]
        }
    };
}
