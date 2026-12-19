import {render} from '@testing-library/react';
import * as React from 'react';

import {WidgetGallery} from './widget-gallery';

describe('WidgetGallery', () => {
    beforeEach(() => {
        const base = document.createElement('base');
        base.setAttribute('href', '/');
        document.head.appendChild(base);
    });

    afterEach(() => {
        document.querySelector('base')?.remove();
    });

    function widgetUrls(container: HTMLElement) {
        const iframes = Array.from(container.querySelectorAll('iframe')).map(el => el.getAttribute('src'));
        const previews = Array.from(container.querySelectorAll('a[target="widget_preview"]')).map(el => el.getAttribute('href'));
        return {iframes, previews};
    }

    it('includes only encoded name parameter when only name is provided', () => {
        const {container} = render(<WidgetGallery namespace='argo' name='my-wf' />);
        const {iframes, previews} = widgetUrls(container);
        const expected = ['/widgets/workflow-status-badges/argo?name=my-wf', '/widgets/workflow-graphs/argo?name=my-wf'];

        expect(iframes).toEqual(expected);
        expect(previews).toEqual(expected);
    });

    it('includes only encoded label parameter when only label is provided', () => {
        const {container} = render(<WidgetGallery namespace='argo' label='workflows.argoproj.io/workflow-template=my-template' />);
        const {iframes, previews} = widgetUrls(container);
        const expected = [
            '/widgets/workflow-status-badges/argo?label=workflows.argoproj.io%2Fworkflow-template%3Dmy-template',
            '/widgets/workflow-graphs/argo?label=workflows.argoproj.io%2Fworkflow-template%3Dmy-template'
        ];

        expect(iframes).toEqual(expected);
        expect(previews).toEqual(expected);
    });

    it('omits query string when neither name nor label is provided', () => {
        const {container} = render(<WidgetGallery namespace='argo' />);
        const {iframes, previews} = widgetUrls(container);
        const expected = ['/widgets/workflow-status-badges/argo', '/widgets/workflow-graphs/argo'];

        expect(iframes).toEqual(expected);
        expect(previews).toEqual(expected);
    });

    it('encodes both name and label when both are provided', () => {
        const {container} = render(<WidgetGallery namespace='argo' name='my-wf' label='app.kubernetes.io/name=demo' />);
        const {iframes, previews} = widgetUrls(container);
        const expected = [
            '/widgets/workflow-status-badges/argo?name=my-wf&label=app.kubernetes.io%2Fname%3Ddemo',
            '/widgets/workflow-graphs/argo?name=my-wf&label=app.kubernetes.io%2Fname%3Ddemo'
        ];

        expect(iframes).toEqual(expected);
        expect(previews).toEqual(expected);
    });

    it('preserves custom base href', () => {
        document.querySelector('base')!.setAttribute('href', '/argo/');
        const {container} = render(<WidgetGallery namespace='argo' name='my-wf' />);
        const {iframes, previews} = widgetUrls(container);
        const expected = ['/argo/widgets/workflow-status-badges/argo?name=my-wf', '/argo/widgets/workflow-graphs/argo?name=my-wf'];

        expect(iframes).toEqual(expected);
        expect(previews).toEqual(expected);
    });
});
