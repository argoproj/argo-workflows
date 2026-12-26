import {Page} from 'argo-ui/src/components/page/page';
import {SlidingPanel} from 'argo-ui/src/components/sliding-panel/sliding-panel';
import * as React from 'react';
import {useContext, useEffect, useRef, useState} from 'react';
import {RouteComponentProps} from 'react-router-dom';

import {uiUrl} from '../shared/base';
import {ErrorNotice} from '../shared/components/error-notice';
import {ExampleManifests} from '../shared/components/example-manifests';
import {InfoIcon} from '../shared/components/fa-icons';
import {Loading} from '../shared/components/loading';
import {TimestampSwitch} from '../shared/components/timestamp';
import {ZeroState} from '../shared/components/zero-state';
import {Context} from '../shared/context';
import {Footnote} from '../shared/footnote';
import {historyUrl} from '../shared/history';
import {CronWorkflow} from '../shared/models';
import * as nsUtils from '../shared/namespaces';
import {services} from '../shared/services';
import {useCollectEvent} from '../shared/use-collect-event';
import {useQueryParams} from '../shared/use-query-params';
import useTimestamp, {TIMESTAMP_KEYS} from '../shared/use-timestamp';
import {CronWorkflowCreator} from './cron-workflow-creator';
import {CronWorkflowFilters} from './cron-workflow-filters';
import {cronWorkflowFilterSearchParams, cronWorkflowLabelsFromQueryParams, cronWorkflowStatesFromQueryParams} from './cron-workflow-list-filters';
import {CronWorkflowRow} from './cron-workflow-row';

import './cron-workflow-list.scss';

const learnMore = (
    <a href='https://argo-workflows.readthedocs.io/en/latest/cron-workflows/' target='_blank' rel='noreferrer'>
        Learn more
    </a>
);

export function CronWorkflowList({match, location, history}: RouteComponentProps<any>) {
    const queryParams = new URLSearchParams(location.search);
    const {navigation} = useContext(Context);

    // state for URL, query, and label parameters
    const isFirstRender = useRef(true);
    const [namespace, setNamespace] = useState<string>(nsUtils.getNamespace(match.params.namespace) || '');
    const [sidePanel, setSidePanel] = useState(queryParams.get('sidePanel') === 'true');
    const [labels, setLabels] = useState<string[]>(cronWorkflowLabelsFromQueryParams(queryParams));
    const [states, setStates] = useState<string[]>(cronWorkflowStatesFromQueryParams(queryParams));

    const [storedDisplayISOFormatCreation, setStoredDisplayISOFormatCreation] = useTimestamp(TIMESTAMP_KEYS.CRON_WORKFLOW_LIST_CREATION);
    const [storedDisplayISOFormatNextScheduled, setStoredDisplayISOFormatNextScheduled] = useTimestamp(TIMESTAMP_KEYS.CRON_WORKFLOW_LIST_NEXT_SCHEDULED);

    useEffect(
        useQueryParams(history, p => {
            setSidePanel(p.get('sidePanel') === 'true');
            setLabels(cronWorkflowLabelsFromQueryParams(p));
            setStates(cronWorkflowStatesFromQueryParams(p));
            // Restore the namespace in the same update as the filters, so the
            // save effect below never sees restored filters with a stale
            // namespace and pushes a URL that truncates Forward history.
            // Managed-namespace URLs carry it as a query param; otherwise it
            // is the path segment after 'cron-workflows'.
            // Match against the known list root (including any base href)
            // so a namespace named 'cron-workflows' and a base href ending
            // in 'cron-workflows' both restore correctly, and deeper
            // routes such as details pages are ignored.
            const pathNamespace = nsUtils.namespaceFromListPath(history.location.pathname, uiUrl('cron-workflows'));
            if (pathNamespace !== null) {
                // A managed namespace always wins over a conflicting query
                // value, exactly as on initial load (getNamespace favours it).
                const restoredNamespace = nsUtils.getManagedNamespace() ? nsUtils.getNamespace(p.get('namespace') || '') : pathNamespace;
                setNamespace(restoredNamespace);
                // Keep the shared namespace (navigation links) in step too;
                // the matching-URL guard skips historyUrl, which normally
                // updates it.
                nsUtils.setCurrentNamespace(restoredNamespace);
            }
        }),
        [history]
    );

    // Back/Forward across namespaces keeps this component mounted, so follow
    // the route param instead of keeping the namespace from first render.
    useEffect(() => {
        const routeNamespace = nsUtils.getNamespace(match.params.namespace);
        if (routeNamespace) {
            setNamespace(routeNamespace);
            nsUtils.setCurrentNamespace(routeNamespace);
        }
    }, [match.params.namespace]);

    // save history
    useEffect(() => {
        const params = cronWorkflowFilterSearchParams(labels, states, sidePanel);
        // Restoring filters from a Back/Forward entry already matches the URL;
        // pushing again would truncate the forward history.
        const canonical = (search: URLSearchParams) =>
            [...search.entries()]
                .sort()
                .map(([key, value]) => `${key}=${value}`)
                .join('&');
        // With a managed namespace the namespace travels as a query param
        // instead of in the path, so include it when comparing with the URL.
        const expectedParams = new URLSearchParams(params);
        if (nsUtils.getManagedNamespace() && namespace) {
            expectedParams.set('namespace', namespace);
        }
        // Compare the full path under the configured base href: a suffix
        // match would mistake the all-namespace route for a namespaced one
        // when the base href ends in 'cron-workflows' and that namespace is
        // selected, swallowing the selection without updating the URL.
        // Only a managed namespace keeps the path at the root; otherwise
        // the path namespace must equal the selected namespace.
        const pathNamespace = nsUtils.namespaceFromListPath(location.pathname, uiUrl('cron-workflows'));
        const onListPage = pathNamespace !== null && (nsUtils.getManagedNamespace() ? pathNamespace === '' : pathNamespace === namespace);
        if (!isFirstRender.current && onListPage && canonical(expectedParams) === canonical(new URLSearchParams(location.search))) {
            return;
        }
        (isFirstRender.current ? history.replace : history.push)(
            historyUrl('cron-workflows' + (nsUtils.getManagedNamespace() ? '' : '/{namespace}'), {
                namespace,
                extraSearchParams: params
            })
        );
        isFirstRender.current = false;
    }, [namespace, sidePanel, labels.toString(), states.toString()]); // referential equality, so use values, not refs

    // internal state
    const [error, setError] = useState<Error>();
    const [cronWorkflows, setCronWorkflows] = useState<CronWorkflow[]>();
    // Tie displayed rows (and errors) to the query that produced them:
    // Back/Forward can change namespace/filters on the mounted list, and
    // rows from the previous scope must not stay clickable while the new
    // request is pending or after it fails.
    const queryKey = JSON.stringify([namespace, labels, states]);
    const [cronWorkflowsQueryKey, setCronWorkflowsQueryKey] = useState<string>();
    const [errorQueryKey, setErrorQueryKey] = useState<string>();
    const currentCronWorkflows = cronWorkflowsQueryKey === queryKey ? cronWorkflows : undefined;
    const currentError = errorQueryKey === queryKey ? error : undefined;

    useEffect(() => {
        // Ignore completions from superseded requests (e.g. an earlier
        // history entry) so they cannot overwrite the current view.
        let cancelled = false;
        (async () => {
            try {
                const list = await services.cronWorkflows.list(namespace, labels);
                if (cancelled) {
                    return;
                }
                if (states.length === 1) {
                    if (states.includes('Suspended')) {
                        setCronWorkflows(list.filter(el => el.spec.suspend === true));
                    } else {
                        setCronWorkflows(list.filter(el => el.spec.suspend !== true));
                    }
                } else {
                    setCronWorkflows(list);
                }
                setCronWorkflowsQueryKey(queryKey);
                setError(null);
                setErrorQueryKey(queryKey);
            } catch (newError) {
                if (!cancelled) {
                    setError(newError);
                    setErrorQueryKey(queryKey);
                }
            }
        })();
        return () => {
            cancelled = true;
        };
    }, [namespace, labels.toString(), states.toString()]); // referential equality, so use values, not refs

    useCollectEvent('openedCronWorkflowList');

    return (
        <Page
            title='Cron Workflows'
            toolbar={{
                breadcrumbs: [
                    {title: 'Cron Workflows', path: uiUrl('cron-workflows')},
                    {title: namespace, path: uiUrl('cron-workflows/' + namespace)}
                ],
                actionMenu: {
                    items: [
                        {
                            title: 'Create New Cron Workflow',
                            iconClassName: 'fa fa-plus',
                            action: () => setSidePanel(true)
                        }
                    ]
                }
            }}>
            <div className='row'>
                <div className='columns small-12 xlarge-2'>
                    <div>
                        <CronWorkflowFilters
                            cronWorkflows={currentCronWorkflows || []}
                            namespace={namespace}
                            labels={labels}
                            states={states}
                            onChange={(namespaceValue: string, labelsValue: string[], stateValue: string[]) => {
                                setNamespace(namespaceValue);
                                setLabels(labelsValue);
                                setStates(stateValue);
                            }}
                        />
                    </div>
                </div>
                <div className='columns small-12 xlarge-10'>
                    <ErrorNotice error={currentError} />
                    {!currentCronWorkflows ? (
                        currentError ? null : (
                            <Loading />
                        )
                    ) : currentCronWorkflows.length === 0 ? (
                        <ZeroState title='No cron workflows'>
                            <p>You can create new cron workflows here or using the CLI.</p>
                            <p>
                                <ExampleManifests />. {learnMore}.
                            </p>
                        </ZeroState>
                    ) : (
                        <>
                            <div className='argo-table-list'>
                                <div className='row argo-table-list__head'>
                                    <div className='columns small-1' />
                                    <div className='columns small-2'>NAME</div>
                                    <div className='columns small-2'>NAMESPACE</div>
                                    <div className='columns small-1'>TimeZone</div>
                                    <div className='columns small-1'>SCHEDULES</div>
                                    <div className='columns small-1' />
                                    <div className='columns small-2'>
                                        CREATED{' '}
                                        <TimestampSwitch storedDisplayISOFormat={storedDisplayISOFormatCreation} setStoredDisplayISOFormat={setStoredDisplayISOFormatCreation} />
                                    </div>
                                    <div className='columns small-2'>
                                        NEXT RUN{' '}
                                        <TimestampSwitch
                                            storedDisplayISOFormat={storedDisplayISOFormatNextScheduled}
                                            setStoredDisplayISOFormat={setStoredDisplayISOFormatNextScheduled}
                                        />
                                    </div>
                                </div>
                                {currentCronWorkflows.map(w => {
                                    return (
                                        <CronWorkflowRow
                                            workflow={w}
                                            displayISOFormatCreation={storedDisplayISOFormatCreation}
                                            displayISOFormatNextScheduled={storedDisplayISOFormatNextScheduled}
                                            key={`{w.metadata.namespace}/${w.metadata.name}`}
                                        />
                                    );
                                })}
                            </div>
                            <Footnote>
                                <InfoIcon /> Cron workflows are workflows that run on a preset schedule. Next scheduled run assumes workflow-controller is in UTC.{' '}
                                <ExampleManifests />. {learnMore}.
                            </Footnote>
                        </>
                    )}
                </div>
            </div>
            <SlidingPanel isShown={sidePanel} onClose={() => setSidePanel(false)}>
                <CronWorkflowCreator namespace={namespace} onCreate={wf => navigation.goto(uiUrl(`cron-workflows/${wf.metadata.namespace}/${wf.metadata.name}`))} />
            </SlidingPanel>
        </Page>
    );
}
