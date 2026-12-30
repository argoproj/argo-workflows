import * as React from 'react';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';

export default function MarkdownArtifact({text}: {text: string}) {
    // This preview runs in the UI document, outside the artifact server's sandbox.
    return (
        <div style={{maxHeight: 500, overflow: 'auto', overflowWrap: 'anywhere'}}>
            <ReactMarkdown skipHtml remarkPlugins={[remarkGfm]} disallowedElements={['a']} unwrapDisallowed components={{img: ImageDescription}}>
                {text}
            </ReactMarkdown>
        </div>
    );
}

function ImageDescription({alt}: {alt?: string}) {
    return <>{alt}</>;
}
