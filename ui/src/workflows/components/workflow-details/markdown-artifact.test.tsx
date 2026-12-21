import {render} from '@testing-library/react';
import * as React from 'react';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';

import MarkdownArtifact from './markdown-artifact';

// Jest stubs the ESM parser. Playwright exercises the real Markdown output.
jest.mock('react-markdown', () => ({__esModule: true, default: jest.fn(() => null)}));

it('enables GFM, skips HTML, unwraps links and replaces images with their descriptions', () => {
    const text = '![Chart](https://example.org/chart.png)';
    render(<MarkdownArtifact text={text} />);

    const props = (ReactMarkdown as jest.Mock).mock.calls[0][0];
    expect(props).toMatchObject({children: text, skipHtml: true, remarkPlugins: [remarkGfm], disallowedElements: ['a'], unwrapDisallowed: true});

    const ImageDescription = props.components.img;
    const {container, rerender} = render(<ImageDescription alt='Chart' />);
    expect(container).toHaveTextContent('Chart');
    expect(container.querySelector('img')).toBeNull();
    rerender(<ImageDescription />);
    expect(container).toBeEmptyDOMElement();
});
