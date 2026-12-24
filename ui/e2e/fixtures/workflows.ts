// Minimal, deterministic workflow (and workflow template and cron workflow)
// manifests for tests. Kept as typed builders
// (rather than YAML files) so they are dependency-free and refactor-safe.
// All use argosay, the lightweight image the Go e2e suite relies on.

import {NAMESPACE} from './auth';

export const TEST_LABEL = 'workflows.argoproj.io/test';

export interface TestResource {
    metadata: {generateName?: string; name?: string; namespace?: string; labels?: Record<string, string>; annotations?: Record<string, string>};
    spec: unknown;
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

export const UPLOAD_CONTENT = 'hello uploaded e2e';

export function artifactWorkflowTemplate(clusterScoped = false, generateName = 'e2e-artifact-'): TestResource {
    const {metadata} = base(generateName);
    if (clusterScoped) {
        delete metadata.namespace;
    }
    return {
        metadata,
        spec: {
            entrypoint: 'main',
            arguments: {
                artifacts: [
                    {
                        name: 'input-artifact',
                        s3: {
                            endpoint: 'minio:9000',
                            bucket: 'my-bucket',
                            insecure: true,
                            accessKeySecret: {name: 'my-minio-cred', key: 'accesskey'},
                            secretKeySecret: {name: 'my-minio-cred', key: 'secretkey'},
                            // Placeholder: an upload from the submit panel replaces it.
                            key: 'e2e/placeholder.txt'
                        }
                    }
                ]
            },
            templates: [
                {
                    name: 'main',
                    inputs: {artifacts: [{name: 'input-artifact', path: '/tmp/input.txt'}]},
                    container: {image: ARGOSAY, args: ['assert_contains', '/tmp/input.txt', UPLOAD_CONTENT]}
                }
            ]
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
