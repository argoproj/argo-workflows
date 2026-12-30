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
import {useCollectEvent} from '../../../shared/use-collect-event';

const MarkdownArtifact = React.lazy(() => import('./markdown-artifact'));

const artifactApiPathPrefixes = ['artifact-files/', 'artifacts/', 'input-artifacts/', 'artifacts-by-uid/', 'input-artifacts-by-uid/', 'upload-artifacts/'];

/** Rewrite artifact-server redirects that omit the UI base href (e.g. /argo/). */
export function artifactApiRedirectUrl(location: string): string {
    if (location.startsWith('http')) {
        const u = new URL(location);
        return artifactApiRedirectUrl(u.pathname + u.search);
    }
    const queryIndex = location.indexOf('?');
    const path = queryIndex === -1 ? location : location.slice(0, queryIndex);
    const query = queryIndex === -1 ? '' : location.slice(queryIndex);
    if (!path.startsWith('/')) {
        return new URL(location, window.location.href).href;
    }
    const rel = path.slice(1);
    if (artifactApiPathPrefixes.some(prefix => rel.startsWith(prefix))) {
        return `${apiUrl(rel)}${query}`;
    }
    return new URL(location, window.location.href).href;
}

async function fetchArtifactText(artifactRelPath: string, signal: AbortSignal): Promise<{text: string; responseURL: string}> {
    let url = apiUrl(artifactRelPath);
    for (let hops = 0; hops < 8; hops++) {
        const res = await fetch(url, {credentials: 'include', redirect: 'manual', signal});
        if (res.status >= 300 && res.status < 400) {
            const location = res.headers.get('Location');
            if (!location) {
                throw new Error(`HTTP ${res.status} redirect without Location`);
            }
            url = artifactApiRedirectUrl(location);
            continue;
        }
        if (!res.ok) {
            throw new Error(`HTTP ${res.status}`);
        }
        return {text: await res.text(), responseURL: res.url};
    }
    throw new Error('too many artifact redirects');
}

export function isArtifactDirectoryResponse(responseURL: string, textPath: string, text?: string): boolean {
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

export function artifactListingDocument(html: string, listingBaseHref: string): string {
    const body = html.trimStart();
    const lower = body.toLowerCase();
    if (!lower.startsWith('<html')) {
        return `<!doctype html><html><head><base href="${listingBaseHref}"></head><body>${body}</body></html>`;
    }
    if (lower.includes('<base ')) {
        return body;
    }
    return body.replace(/<head([^>]*)>/i, `<head$1><base href="${listingBaseHref}">`);
}

const iframeStyle: React.CSSProperties = {width: '100%', height: '500px', border: 'none'};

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

    const artifactRelPath = !artifact.deleted && !tgz ? services.workflows.artifactPath(workflow, artifact.nodeId, artifact.name, archived, input) : undefined;
    const loadsInlineText = !!(artifactRelPath && !isDir && (ext === 'json' || markdown));

    useEffect(() => {
        setPreview(undefined);
        if (!artifactRelPath) {
            return;
        }
        if (!loadsInlineText && !isDir) {
            return;
        }
        const controller = new AbortController();
        let active = true;
        fetchArtifactText(artifactRelPath, controller.signal)
            .then(({text, responseURL}) => {
                const directory = isDir || isArtifactDirectoryResponse(responseURL, artifactRelPath, text);
                if (active) {
                    setPreview({path: artifactRelPath, text, directory});
                }
            })
            .catch(error => {
                if (active && error?.name !== 'AbortError') {
                    setPreview({path: artifactRelPath, error});
                }
            });
        return () => {
            active = false;
            controller.abort();
        };
    }, [artifactRelPath, isDir, loadsInlineText]);

    const current = preview?.path === artifactRelPath ? preview : undefined;
    const markdownInlineReady = !!(current && !current.directory && !current.error);
    const listingHtml = current?.directory && current.text ? current.text : undefined;
    const listingBaseHref = artifactRelPath ? new URL(`${apiUrl(artifactRelPath)}/`, window.location.href).href : new URL(downloadUrl, window.location.href).href;
    const showIframeBrowse = !loadsInlineText || !!current?.directory || (markdown && !markdownInlineReady) || !!current?.error;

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
                        ) : show ? (
                            <>
                                {current?.error && <ErrorNotice error={current.error} />}
                                <ViewBox>
                                    {listingHtml ? (
                                        <iframe srcDoc={artifactListingDocument(listingHtml, listingBaseHref)} style={iframeStyle} title='Artifact directory' />
                                    ) : isDir && !current ? (
                                        <Loading />
                                    ) : showIframeBrowse ? (
                                        <iframe src={downloadUrl} style={iframeStyle} title='Artifact preview' />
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
                            </>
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
