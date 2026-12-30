import * as React from 'react';

import {uiUrl, uiUrlWithParams} from '../shared/base';

function widgetUrl(kind: string, namespace: string, name?: string, label?: string): string {
    const params = new URLSearchParams();
    if (name) {
        params.set('name', name);
    }
    if (label) {
        params.set('label', label);
    }
    const path = `widgets/${kind}/${namespace}`;
    return params.toString() ? uiUrlWithParams(path, params) : uiUrl(path);
}

export const WidgetGallery = ({namespace, name, label}: {namespace: string; name?: string; label?: string}) => (
    <div className='white-box' style={{marginTop: 20}}>
        <h3>Widgets</h3>
        <p>
            These widgets can be embedded inside other applications.{' '}
            <a href='https://argo-workflows.readthedocs.io/en/latest/widgets' target='_blank' rel='noreferrer'>
                Learn more
            </a>
        </p>
        {[
            {
                title: 'Status Badge',
                description: 'An embeddable status badge that automatically updates when the workflow completes.',
                url: widgetUrl('workflow-status-badges', namespace, name, label),
                parameters: [
                    {
                        name: 'target',
                        defaultValue: '_top',
                        description: 'Which frame to open the workflow in when clicked.'
                    }
                ],
                width: 200,
                height: 20
            },
            {
                title: 'Graph',
                description: `A graph of the workflow that automatically updates when nodes change state.`,
                url: widgetUrl('workflow-graphs', namespace, name, label),
                parameters: [
                    {
                        name: 'target',
                        defaultValue: '_top',
                        description: 'Which frame to open the workflow in when clicked.'
                    },
                    {name: 'showOptions', defaultValue: 'false', description: 'Show the rendering options'},
                    {name: 'nodeSize', defaultValue: '32', description: 'The size of the nodes'}
                ],
                width: 400,
                height: 200
            }
        ].map(({title, description, width, height, url, parameters}) => (
            <>
                <h5>{title}</h5>
                <p>{description}</p>
                <div style={{margin: '20px'}}>
                    <iframe frameBorder={0} width={width} height={height} src={url} />
                </div>
                <ul>
                    {parameters.map(p => (
                        <li key={p.name}>
                            {p.name}: {p.description} {!!p.defaultValue && '(default "' + p.defaultValue + '")'}
                        </li>
                    ))}
                </ul>
                <p>
                    <a href={url} target='widget_preview'>
                        Preview <i className='fas fa-external-link-alt' />
                    </a>
                </p>
            </>
        ))}
        <p>
            Widgets not loading? Check for{' '}
            <a href='https://argo-workflows.readthedocs.io/en/latest/widgets' target='_blank' rel='noreferrer'>
                solutions in the docs
            </a>
            .
        </p>
    </div>
);
