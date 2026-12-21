import * as React from 'react';
import {useEffect, useState} from 'react';

import {artifactKey, artifactURN} from '../../../shared/artifacts';
import {apiUrl} from '../../../shared/base';
import ErrorBoundary from '../../../shared/components/error-boundary';
import {ErrorNotice} from '../../../shared/components/error-notice';
import {FirstTimeUserPanel} from '../../../shared/components/first-time-user-panel';
import {GiveFeedbackLink} from '../../../shared/components/give-feedback-link';
import {LinkButton} from '../../../shared/components/link-button';
import {Loading} from '../../../shared/components/loading';
import {SuspenseMonacoEditor} from '../../../shared/components/suspense-monaco-editor';
import {Artifact, ArtifactRepository, execSpec, Workflow} from '../../../shared/models';
import {services} from '../../../shared/services';
import requests from '../../../shared/services/requests';
import {useCollectEvent} from '../../../shared/use-collect-event';

const MarkdownArtifact = React.lazy(() => import('./markdown-artifact'));

function isArtifactDirectoryResponse(responseURL: string, textPath: string, text?: string): boolean {
    const body = text?.trimStart() ?? '';
    if (body.toLowerCase().startsWith('<html') && body.includes('<ul>')) {
        return true;
    }
    if (!responseURL) {
        return false;
    }
    let pathname: string;
    try {
        pathname = new URL(responseURL, window.location.href).pathname;
    } catch {
        pathname = responseURL;
    }
    const candidates = [`/${textPath}/`, `/${textPath}/index.html`, `${apiUrl(textPath)}/`, `${apiUrl(textPath)}/index.html`];
    return candidates.some(suffix => pathname.endsWith(suffix) || responseURL.endsWith(suffix));
}

export function ArtifactPanel({
    workflow,
    artifact,
    archived,
    artifactRepository
}: {
    workflow: Workflow;
    artifact: Artifact & {nodeId: string; artifactNameDiscriminator: string};
    archived: boolean;
    artifactRepository: ArtifactRepository;
}) {
    const input = artifact.artifactNameDiscriminator === 'input';
    const downloadUrl = services.workflows.getArtifactDownloadUrl(workflow, artifact.nodeId, artifact.name, archived, input);

    const urn = artifactURN(artifact, artifactRepository);
    const key = artifactKey(artifact);
    const isDir = key.endsWith('/');
    const filename = key.split('/').pop();
    const ext = filename.split('.').pop();

    const [show, setShow] = useState(false);
    const [preview, setPreview] = useState<{path: string; text?: string; directory?: boolean; error?: Error}>();

    const tgz = !input && !artifact.archive?.none; // the key can be wrong about the file type
    const markdown = /\.(md|markdown)$/i.test(artifact.http ? key.split(/[?#]/, 1)[0] : filename);
    const supported = !tgz && (markdown || isDir || ['gif', 'jpg', 'jpeg', 'json', 'html', 'png', 'txt'].includes(ext));
    useEffect(() => setShow(supported), [downloadUrl, supported]);

    const textPath =
        !artifact.deleted && !tgz && (ext === 'json' || markdown) ? services.workflows.artifactPath(workflow, artifact.nodeId, artifact.name, archived, input) : undefined;
    useEffect(() => {
        setPreview(undefined);
        if (!textPath) {
            return;
        }
        const request = requests.get(textPath).responseType('text');
        let active = true;
        request.then(
            response => {
                // The artifact server redirects directories to a listing or an index page, even if the key looks like a file.
                const url = response.xhr?.responseURL || '';
                const directory = isArtifactDirectoryResponse(url, textPath, response.text);
                if (active) {
                    setPreview({path: textPath, text: response.text, directory});
                }
            },
            error => active && setPreview({path: textPath, error})
        );
        return () => {
            active = false;
            request.abort();
        };
    }, [textPath]);
    const current = preview?.path === textPath ? preview : undefined;
    useCollectEvent('openedArtifactPanel');

    const spec = execSpec(workflow);
    const artifacts = spec.templates.find(t => t.name === workflow.status.nodes[artifact.nodeId].templateName)?.outputs?.artifacts;
    let artifactGCStrategy = '';
    if (artifacts !== undefined) {
        artifactGCStrategy = artifacts.find(a => a.name === artifact.name)?.artifactGC?.strategy || spec.artifactGC?.strategy;
    }

    return (
        <div style={{margin: 16, marginTop: 48}}>
            <FirstTimeUserPanel
                id='ArtifactPanel'
                explanation={
                    'This panel shows your workflow artifacts. This will work for any artifact that the argo-server can access. ' +
                    'That typically means you used access/key to connect to the repository, rather than annotations like eks.amazonaws.com/role-arn.'
                }>
                <ErrorBoundary>
                    <div className='white-box'>
                        <h3>
                            <i className='fa fa-file-alt' /> {artifact.name}
                        </h3>
                        <p>
                            <small>{urn}</small>
                        </p>
                        {artifact.deleted ? (
                            <p>Artifact has been deleted.</p>
                        ) : tgz ? (
                            <p>Artifact cannot be shown because it is a tgz.</p>
                        ) : current?.error ? (
                            <ErrorNotice error={current.error} />
                        ) : show ? (
                            <ViewBox>
                                {!textPath || current?.directory ? (
                                    <iframe src={downloadUrl} style={{width: '100%', height: '500px', border: 'none'}} />
                                ) : !current ? (
                                    <Loading />
                                ) : markdown ? (
                                    <React.Suspense fallback={<Loading />}>
                                        <MarkdownArtifact text={current.text} />
                                    </React.Suspense>
                                ) : (
                                    <SuspenseMonacoEditor
                                        value={current.text}
                                        language='json'
                                        height='500px'
                                        options={{
                                            readOnly: true,
                                            minimap: {
                                                enabled: false
                                            },
                                            guides: {
                                                indentation: true
                                            }
                                        }}
                                    />
                                )}
                            </ViewBox>
                        ) : (
                            <p>
                                Unknown extension &quot;{ext}&quot;, <a onClick={() => setShow(true)}>show anyway</a>.
                            </p>
                        )}
                        {artifactGCStrategy !== '' && artifactGCStrategy !== 'Never' && !artifact.deleted && (
                            <p>Artifact will be automatically deleted shortly after the workflow {artifactGCStrategy === 'OnWorkflowCompletion' ? 'completes' : 'is deleted'}.</p>
                        )}
                        {!artifact.deleted && (
                            <p style={{marginTop: 10}}>
                                <LinkButton to={downloadUrl}>
                                    <i className='fa fa-download' /> {filename || 'Download'}
                                </LinkButton>
                            </p>
                        )}
                        <GiveFeedbackLink href='https://github.com/argoproj/argo-workflows/issues/7743' />
                    </div>
                </ErrorBoundary>
            </FirstTimeUserPanel>
        </div>
    );
}

const ViewBox = ({children}: {children: React.ReactElement}) => <div style={{border: 'solid 1px #ddd', padding: 10}}>{children}</div>;
