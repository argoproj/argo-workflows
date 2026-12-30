import {fireEvent, render, screen, waitFor} from '@testing-library/react';
import * as React from 'react';

import {apiUrl} from '../../../shared/base';
import {Workflow} from '../../../shared/models';
import {services} from '../../../shared/services';
import {artifactApiRedirectUrl, artifactListingDocument, ArtifactPanel, isArtifactDirectoryResponse} from './artifact-panel';

jest.mock('../../../shared/use-collect-event', () => ({useCollectEvent: jest.fn()}));
jest.mock('../../../shared/components/loading', () => ({Loading: () => <div role='status'>Loading</div>}));
jest.mock('../../../shared/components/suspense-monaco-editor', () => ({SuspenseMonacoEditor: ({value}: {value: string}) => <div data-testid='json-editor'>{value}</div>}));
jest.mock('./markdown-artifact', () => ({
    __esModule: true,
    default: ({text}: {text: string}) => <div data-testid='markdown-preview'>{text}</div>
}));

const workflow = {
    metadata: {name: 'my-wf', namespace: 'argo', uid: 'workflow-uid'},
    spec: {templates: [{name: 'main'}]},
    status: {nodes: {node: {templateName: 'main'}}}
} as unknown as Workflow;

type Props = React.ComponentProps<typeof ArtifactPanel>;

function artifact(filename: string, extra: Partial<Props['artifact']> = {}): Props['artifact'] {
    return {name: 'report', nodeId: 'node', artifactNameDiscriminator: 'output', s3: {key: filename}, archive: {none: {}}, ...extra};
}

function panel(value: Props['artifact'], archived = false) {
    return <ArtifactPanel workflow={workflow} artifact={value} archived={archived} artifactRepository={{}} />;
}

function mockFetch(promise: Promise<{text: string; responseURL?: string}>) {
    const fetchMock = jest.fn(
        (_url: string, init?: RequestInit) =>
            new Promise((resolve, reject) => {
                if (init?.signal?.aborted) {
                    reject(new DOMException('Aborted', 'AbortError'));
                    return;
                }
                init?.signal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')));
                promise.then(
                    ({text, responseURL}) =>
                        resolve({
                            ok: true,
                            status: 200,
                            url: responseURL ?? String(_url),
                            headers: {get: (): string | null => null},
                            text: async (): Promise<string> => text
                        } as unknown as Response),
                    reject
                );
            })
    );
    global.fetch = fetchMock as typeof fetch;
    return fetchMock;
}

function mockFetchReject(error: Error) {
    global.fetch = jest.fn(() => Promise.reject(error)) as typeof fetch;
}

describe('ArtifactPanel previews', () => {
    beforeEach(() => {
        jest.clearAllMocks();
        mockFetch(Promise.resolve({text: '# Run summary'}));
        localStorage.setItem('FirstTimeUserPanel/ArtifactPanel', 'true');
    });

    afterEach(() => localStorage.clear());

    it.each(['report.md', 'report.markdown', 'REPORT.MD', 'REPORT.MARKDOWN'])('previews %s without an iframe and keeps the download button', async filename => {
        const value = artifact(filename);
        const {container} = render(panel(value));

        expect(await screen.findByTestId('markdown-preview')).toHaveTextContent('# Run summary');
        expect(global.fetch).toHaveBeenCalledWith(
            apiUrl(services.workflows.artifactPath(workflow, 'node', 'report', false, false)),
            expect.objectContaining({credentials: 'include', redirect: 'manual'})
        );
        expect(container.querySelector('iframe')).toBeNull();
        expect(screen.getByRole('button', {name: filename})).toBeInTheDocument();
    });

    it.each(['report.md?x=1', 'report.MARKDOWN#summary'])('uses the HTTP path for preview and keeps the download label %s', async filename => {
        render(panel(artifact(filename, {s3: undefined, http: {url: `https://example.org/${filename}`}})));

        expect(await screen.findByTestId('markdown-preview')).toHaveTextContent('# Run summary');
        expect(screen.getByRole('button', {name: filename})).toBeInTheDocument();
    });

    it.each(['/', '/index.html'])('browses a Markdown-named S3 directory when the server redirects to %s', async suffix => {
        const textPath = services.workflows.artifactPath(workflow, 'node', 'report', false, false);
        const listing = '<html><body><ul></ul></body></html>';
        mockFetch(Promise.resolve({text: listing, responseURL: `https://example.org/${textPath}/${suffix}`}));
        const {container} = render(panel(artifact('reports/summary.md')));

        const listingBase = new URL(`${apiUrl(textPath)}/`, window.location.href).href;
        await waitFor(() => expect(container.querySelector('iframe')).toHaveAttribute('srcDoc', artifactListingDocument(listing, listingBase)));
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
    });

    it('browses a Markdown-named directory when the redirect URL omits the base href', async () => {
        const base = document.createElement('base');
        base.href = '/argo/';
        document.head.appendChild(base);
        try {
            const textPath = services.workflows.artifactPath(workflow, 'node', 'report', false, false);
            const listing = '<html><body><ul>\n<li><a href="./summary.md">summary.md</a></li>\n</ul></body></html>';
            mockFetch(
                Promise.resolve({
                    text: listing,
                    responseURL: `https://example.org/${textPath}/`
                })
            );
            const {container} = render(panel(artifact('reports/summary.md')));

            const listingBase = new URL(`${apiUrl(textPath)}/`, window.location.href).href;
            await waitFor(() => expect(container.querySelector('iframe')).toHaveAttribute('srcDoc', artifactListingDocument(listing, listingBase)));
            expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
        } finally {
            base.remove();
        }
    });

    it('uses the archived input artifact path', async () => {
        render(panel(artifact('report.md', {artifactNameDiscriminator: 'input', archive: undefined}), true));

        await screen.findByTestId('markdown-preview');
        expect(global.fetch).toHaveBeenCalledWith(
            apiUrl(services.workflows.artifactPath(workflow, 'node', 'report', true, true)),
            expect.objectContaining({credentials: 'include'})
        );
    });

    it('does not preview compressed Markdown outputs', () => {
        render(panel(artifact('report.md', {archive: undefined})));

        expect(screen.getByText('Artifact cannot be shown because it is a tgz.')).toBeInTheDocument();
        expect(global.fetch).not.toHaveBeenCalled();
    });

    it('does not preview deleted Markdown artifacts', () => {
        render(panel(artifact('report.md', {deleted: true})));

        expect(screen.getByText('Artifact has been deleted.')).toBeInTheDocument();
        expect(global.fetch).not.toHaveBeenCalled();
    });

    it('updates preview support when compression changes without changing the download URL', async () => {
        const {rerender} = render(panel(artifact('report.md')));
        await screen.findByTestId('markdown-preview');

        rerender(panel(artifact('report.md', {archive: undefined})));
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
        expect(screen.getByText('Artifact cannot be shown because it is a tgz.')).toBeInTheDocument();

        rerender(panel(artifact('report.md')));
        expect(await screen.findByTestId('markdown-preview')).toBeInTheDocument();
    });

    it('shows an empty Markdown artifact once the text arrives', async () => {
        mockFetch(Promise.resolve({text: ''}));
        const {container} = render(panel(artifact('empty.md')));

        expect(container.querySelector('iframe')).toBeInTheDocument();
        expect(await screen.findByTestId('markdown-preview')).toBeEmptyDOMElement();
        expect(container.querySelector('iframe')).toBeNull();
    });

    it('previews a directory artifact using fetched listing HTML', async () => {
        const textPath = services.workflows.artifactPath(workflow, 'node', 'report', false, false);
        const listing = '<html><body><ul><li><a href="./summary.md">summary.md</a></li></ul></body></html>';
        mockFetch(Promise.resolve({text: listing, responseURL: `https://example.org/${textPath}/`}));
        const {container} = render(panel(artifact('reports/summary.md/')));

        expect(global.fetch).toHaveBeenCalledWith(apiUrl(textPath), expect.objectContaining({credentials: 'include'}));
        const listingBase = new URL(`${apiUrl(textPath)}/`, window.location.href).href;
        await waitFor(() => expect(container.querySelector('iframe')).toHaveAttribute('srcDoc', artifactListingDocument(listing, listingBase)));
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
    });

    it.each(['report.md', 'report.json'])('keeps the iframe and download available after dismissing the preview error for %s', async filename => {
        mockFetchReject(new Error('Artifact unavailable'));
        const {container} = render(panel(artifact(filename)));

        expect(await screen.findByText('Artifact unavailable')).toBeInTheDocument();
        expect(screen.queryByRole('status')).not.toBeInTheDocument();
        const iframe = container.querySelector('iframe');
        expect(iframe).toHaveAttribute('src', services.workflows.getArtifactDownloadUrl(workflow, 'node', 'report', false, false));

        fireEvent.click(container.querySelector('.fa-times')!);
        expect(screen.queryByText('Artifact unavailable')).not.toBeInTheDocument();
        expect(iframe).toBeInTheDocument();
        expect(screen.getByRole('button', {name: filename})).toBeInTheDocument();
    });

    it('ignores the cancellation error when switching from Markdown to JSON', async () => {
        mockFetch(new Promise(() => {}));
        const {rerender} = render(panel(artifact('report.md')));

        mockFetch(Promise.resolve({text: '{}'}));
        rerender(panel(artifact('results.json', {name: 'results'})));

        expect(await screen.findByTestId('json-editor')).toHaveTextContent('{}');
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('keeps the existing JSON editor preview after loading a JSON artifact', async () => {
        const text = '{"result":"Passed"}';
        mockFetch(Promise.resolve({text}));
        const {container} = render(panel(artifact('report.json')));

        expect(container.querySelector('iframe')).toBeNull();
        expect(await screen.findByTestId('json-editor')).toHaveTextContent(text);
        expect(global.fetch).toHaveBeenCalledWith(apiUrl(services.workflows.artifactPath(workflow, 'node', 'report', false, false)), expect.any(Object));
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
        expect(container.querySelector('iframe')).toBeNull();
    });

    it('keeps the existing iframe preview for plain text artifacts', () => {
        const value = artifact('report.txt');
        const {container} = render(panel(value));

        expect(container.querySelector('iframe')).toHaveAttribute('src', services.workflows.getArtifactDownloadUrl(workflow, 'node', 'report', false, false));
        expect(global.fetch).not.toHaveBeenCalled();
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
    });

    it('shows an iframe after choosing to preview an unsupported extension', () => {
        const {container} = render(panel(artifact('report.bin')));

        expect(screen.getByText(/Unknown extension "bin"/)).toBeInTheDocument();
        expect(container.querySelector('iframe')).toBeNull();

        fireEvent.click(screen.getByText('show anyway'));
        expect(container.querySelector('iframe')).toHaveAttribute('src', services.workflows.getArtifactDownloadUrl(workflow, 'node', 'report', false, false));
    });

    it('shows artifact GC messaging from template output configuration', () => {
        const wf = {
            ...workflow,
            spec: {
                templates: [
                    {
                        name: 'main',
                        outputs: {artifacts: [{name: 'report', artifactGC: {strategy: 'OnWorkflowCompletion'}}]}
                    }
                ]
            }
        } as unknown as Workflow;

        render(<ArtifactPanel workflow={wf} artifact={artifact('report.md')} archived={false} artifactRepository={{}} />);

        expect(screen.getByText(/automatically deleted shortly after the workflow completes/)).toBeInTheDocument();
    });
});

describe('artifact directory helpers', () => {
    const textPath = 'artifact-files/my-ns/workflows/workflow-uid/outputs/report';

    it('rewrites unprefixed artifact-server redirects under a base href', () => {
        const base = document.createElement('base');
        base.href = '/argo/';
        document.head.appendChild(base);
        try {
            expect(artifactApiRedirectUrl('/artifact-files/argo/workflows/wf/node/outputs/report/')).toBe('/argo/artifact-files/argo/workflows/wf/node/outputs/report/');
        } finally {
            base.remove();
        }
    });

    it('detects directory listings from HTML bodies', () => {
        expect(isArtifactDirectoryResponse('', textPath, '<html><body><ul></ul></body></html>')).toBe(true);
    });

    it('detects directory listings from redirect URLs when the body is not HTML', () => {
        expect(isArtifactDirectoryResponse(`https://example.org/${textPath}/`, textPath, 'not a listing')).toBe(true);
        expect(isArtifactDirectoryResponse(`${apiUrl(textPath)}/index.html`, textPath)).toBe(true);
    });

    it('matches directory suffixes on the raw response URL when URL parsing fails', () => {
        const responseURL = `/${textPath}/`;
        const parse = jest.spyOn(globalThis, 'URL').mockImplementation(() => {
            throw new TypeError('invalid URL');
        });
        try {
            expect(isArtifactDirectoryResponse(responseURL, textPath)).toBe(true);
        } finally {
            parse.mockRestore();
        }
    });

    it('does not treat arbitrary text as a directory listing', () => {
        expect(isArtifactDirectoryResponse('', textPath, '# markdown only')).toBe(false);
    });

    it('wraps non-HTML listing fragments with a base href', () => {
        const base = 'https://host/argo/artifact-files/dir/';
        expect(artifactListingDocument('<ul><li>a</li></ul>', base)).toBe(`<!doctype html><html><head><base href="${base}"></head><body><ul><li>a</li></ul></body></html>`);
    });

    it('does not inject a base href when the listing HTML already has one', () => {
        const html = '<html><head><base href="https://existing/"></head><body></body></html>';
        expect(artifactListingDocument(html, 'https://ignored/')).toBe(html);
    });

    it('injects a base href into HTML listings without one', () => {
        const base = 'https://host/dir/';
        const html = '<html><head></head><body><ul></ul></body></html>';
        expect(artifactListingDocument(html, base)).toBe(html.replace('<head>', `<head><base href="${base}">`));
    });
});
