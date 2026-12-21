import {render, screen, waitFor} from '@testing-library/react';
import * as React from 'react';

import {Workflow} from '../../../shared/models';
import {services} from '../../../shared/services';
import requests from '../../../shared/services/requests';
import {ArtifactPanel} from './artifact-panel';

jest.mock('../../../shared/services/requests');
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

function mockRequest(promise: Promise<{text: string; xhr?: {responseURL: string}}>) {
    const request = Object.assign(promise, {responseType: jest.fn().mockReturnThis(), abort: jest.fn()});
    (requests.get as jest.Mock).mockReturnValue(request);
    return request;
}

describe('ArtifactPanel previews', () => {
    beforeEach(() => {
        jest.clearAllMocks();
        mockRequest(Promise.resolve({text: '# Run summary'}));
        localStorage.setItem('FirstTimeUserPanel/ArtifactPanel', 'true');
    });

    afterEach(() => localStorage.clear());

    it.each(['report.md', 'report.markdown', 'REPORT.MD', 'REPORT.MARKDOWN'])('previews %s without an iframe and keeps the download button', async filename => {
        const value = artifact(filename);
        const {container} = render(panel(value));

        expect(await screen.findByTestId('markdown-preview')).toHaveTextContent('# Run summary');
        expect(requests.get).toHaveBeenCalledTimes(1);
        expect(requests.get).toHaveBeenCalledWith(services.workflows.artifactPath(workflow, 'node', 'report', false, false));
        expect(container.querySelector('iframe')).toBeNull();
        expect(screen.getByRole('button', {name: filename})).toBeInTheDocument();
    });

    it.each(['report.md?x=1', 'report.MARKDOWN#summary'])('uses the HTTP path for preview and keeps the download label %s', async filename => {
        render(panel(artifact(filename, {s3: undefined, http: {url: `https://example.org/${filename}`}})));

        expect(await screen.findByTestId('markdown-preview')).toHaveTextContent('# Run summary');
        expect(screen.getByRole('button', {name: filename})).toBeInTheDocument();
    });

    it.each(['/', '/index.html'])('browses a Markdown-named S3 directory when the server redirects to %s', async suffix => {
        const url = services.workflows.getArtifactDownloadUrl(workflow, 'node', 'report', false, false);
        mockRequest(Promise.resolve({text: '<html><body><ul></ul></body></html>', xhr: {responseURL: `https://example.org${url}${suffix}`}}));
        const {container} = render(panel(artifact('reports/summary.md')));

        await waitFor(() => expect(container.querySelector('iframe')).toHaveAttribute('src', url));
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
    });

    it('browses a Markdown-named directory when the redirect URL omits the base href', async () => {
        const base = document.createElement('base');
        base.href = '/argo/';
        document.head.appendChild(base);
        try {
            const textPath = services.workflows.artifactPath(workflow, 'node', 'report', false, false);
            const url = services.workflows.getArtifactDownloadUrl(workflow, 'node', 'report', false, false);
            mockRequest(
                Promise.resolve({
                    text: '<html><body><ul>\n<li><a href="./summary.md">summary.md</a></li>\n</ul></body></html>',
                    xhr: {responseURL: `https://example.org/${textPath}/`}
                })
            );
            const {container} = render(panel(artifact('reports/summary.md')));

            await waitFor(() => expect(container.querySelector('iframe')).toHaveAttribute('src', url));
            expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
        } finally {
            base.remove();
        }
    });

    it('uses the archived input artifact path', async () => {
        render(panel(artifact('report.md', {artifactNameDiscriminator: 'input', archive: undefined}), true));

        await screen.findByTestId('markdown-preview');
        expect(requests.get).toHaveBeenCalledWith(services.workflows.artifactPath(workflow, 'node', 'report', true, true));
    });

    it('does not preview compressed Markdown outputs', () => {
        render(panel(artifact('report.md', {archive: undefined})));

        expect(screen.getByText('Artifact cannot be shown because it is a tgz.')).toBeInTheDocument();
        expect(requests.get).not.toHaveBeenCalled();
    });

    it('does not preview deleted Markdown artifacts', () => {
        render(panel(artifact('report.md', {deleted: true})));

        expect(screen.getByText('Artifact has been deleted.')).toBeInTheDocument();
        expect(requests.get).not.toHaveBeenCalled();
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
        mockRequest(Promise.resolve({text: ''}));
        render(panel(artifact('empty.md')));

        expect(screen.getByRole('status')).toBeInTheDocument();
        expect(await screen.findByTestId('markdown-preview')).toBeEmptyDOMElement();
        expect(screen.queryByRole('status')).not.toBeInTheDocument();
    });

    it.each(['report.md', 'report.json'])('shows a single error and keeps the download available for %s', async filename => {
        mockRequest(Promise.reject(new Error('Artifact unavailable')));
        const {container} = render(panel(artifact(filename)));

        expect(await screen.findByText('Artifact unavailable')).toBeInTheDocument();
        expect(screen.queryByRole('status')).not.toBeInTheDocument();
        expect(container.querySelector('iframe')).toBeNull();
        expect(screen.getByRole('button', {name: filename})).toBeInTheDocument();
    });

    it('ignores the cancellation error when switching from Markdown to JSON', async () => {
        let reject: (error: Error) => void;
        const pending = mockRequest(new Promise((_, fail) => (reject = fail)));
        pending.abort.mockImplementation(() => reject(new Error('Aborted')));
        const {rerender} = render(panel(artifact('report.md')));

        mockRequest(Promise.resolve({text: '{}'}));
        rerender(panel(artifact('results.json', {name: 'results'})));

        expect(pending.abort).toHaveBeenCalledTimes(1);
        expect(await screen.findByTestId('json-editor')).toHaveTextContent('{}');
        expect(screen.queryByText('Aborted')).not.toBeInTheDocument();
    });

    it('keeps the existing JSON editor preview after loading a JSON artifact', async () => {
        const text = '{"result":"Passed"}';
        mockRequest(Promise.resolve({text}));
        const {container} = render(panel(artifact('report.json')));

        expect(container.querySelector('iframe')).toBeNull();
        expect(await screen.findByTestId('json-editor')).toHaveTextContent(text);
        expect(requests.get).toHaveBeenCalledWith(services.workflows.artifactPath(workflow, 'node', 'report', false, false));
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
        expect(container.querySelector('iframe')).toBeNull();
    });

    it('keeps the existing iframe preview for plain text artifacts', () => {
        const value = artifact('report.txt');
        const {container} = render(panel(value));

        expect(container.querySelector('iframe')).toHaveAttribute('src', services.workflows.getArtifactDownloadUrl(workflow, 'node', 'report', false, false));
        expect(requests.get).not.toHaveBeenCalled();
        expect(screen.queryByTestId('markdown-preview')).not.toBeInTheDocument();
    });
});
