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
import {PaginationPanel} from '../shared/components/pagination-panel';
import {TimestampSwitch} from '../shared/components/timestamp';
import {ZeroState} from '../shared/components/zero-state';
import {Context} from '../shared/context';
import {Footnote} from '../shared/footnote';
import {historyUrl} from '../shared/history';
import {WorkflowTemplate} from '../shared/models';
import * as nsUtils from '../shared/namespaces';
import {Pagination, parseLimit} from '../shared/pagination';
import {ScopedLocalStorage} from '../shared/scoped-local-storage';
import {services} from '../shared/services';
import {useCollectEvent} from '../shared/use-collect-event';
import {useQueryParams} from '../shared/use-query-params';
import useTimestamp, {TIMESTAMP_KEYS} from '../shared/use-timestamp';
import {WorkflowTemplateCreator} from './workflow-template-creator';
import {WorkflowTemplateFilters} from './workflow-template-filters';
import {WorkflowTemplateRow} from './workflow-template-row';

import './workflow-template-list.scss';

const learnMore = (
    <a href='https://argo-workflows.readthedocs.io/en/latest/workflow-templates/' target='_blank' rel='noreferrer'>
        Learn more
    </a>
);

export function WorkflowTemplateList({match, location, history}: RouteComponentProps<any>) {
    // boiler-plate
    const isFirstRender = useRef(true);
    const queryParams = new URLSearchParams(location.search);
    const {navigation} = useContext(Context);

    const storage = new ScopedLocalStorage('WorkflowTemplateListOptions');
    const savedPaginationLimit = storage.getItem('paginationLimit', 0);

    // state for URL and query parameters
    const [namespace, setNamespace] = useState(nsUtils.getNamespace(match.params.namespace) || '');
    const [sidePanel, setSidePanel] = useState(queryParams.get('sidePanel') === 'true');
    const [namePattern, setNamePattern] = useState(queryParams.get('namePattern') || '');
    const [labels, setLabels] = useState<string[]>(() => {
        const savedOptions = storage.getItem('options', {});
        const savedLabels = savedOptions.labels || [];
        const labelQueryParam = queryParams.getAll('label');
        return labelQueryParam.length > 0 ? labelQueryParam : savedLabels;
    });

    const urlLimit = parseLimit(queryParams.get('limit'));
    const [pagination, setPagination] = useState<Pagination>({
        offset: queryParams.get('offset'),
        // A bookmarked limit of 0 would select every result for whoever
        // opens the link, so only a positive URL limit is honoured (as
        // before this change); "all" remains available in the panel.
        limit: urlLimit !== null && urlLimit > 0 ? urlLimit : savedPaginationLimit > 0 ? savedPaginationLimit : 500
    });

    // Latest filter values, so the history listener below can tell whether
    // a Back/Forward restore actually changes the query.
    const namespaceRef = useRef(namespace);
    namespaceRef.current = namespace;
    const namePatternRef = useRef(namePattern);
    namePatternRef.current = namePattern;
    const labelsRef = useRef(labels);
    labelsRef.current = labels;
    const paginationRef = useRef(pagination);
    paginationRef.current = pagination;
    const paginationTouchedRef = useRef(false);

    useEffect(
        useQueryParams(history, p => {
            const restoredNamePattern = p.get('namePattern') || '';
            const restoredLabels = p.getAll('label');
            setSidePanel(p.get('sidePanel') === 'true');
            setNamePattern(restoredNamePattern);
            setLabels(restoredLabels);
            // Restore the namespace in the same update as the filters, so
            // the save effect below never combines the destination filters
            // with the namespace just left and pushes a URL that truncates
            // Forward history. Match against the known list root (including
            // any base href) so deeper routes are ignored; a managed
            // namespace always wins over a conflicting query value, exactly
            // as on initial load.
            const pathNamespace = nsUtils.namespaceFromListPath(history.location.pathname, uiUrl('workflow-templates'));
            let restoredNamespace = namespaceRef.current;
            if (pathNamespace !== null) {
                restoredNamespace = nsUtils.getManagedNamespace() ? nsUtils.getNamespace(p.get('namespace') || '') : pathNamespace;
                setNamespace(restoredNamespace);
                nsUtils.setCurrentNamespace(restoredNamespace);
            }
            // Adopt the restored entry's page as well as its filters, so
            // the URL and the view describe the same page after Back or
            // Forward. An entry without a cursor is the first page; an
            // entry without a (valid) limit falls back to the currently
            // saved size, read fresh rather than captured at mount. A
            // zero limit is only kept when it is this list's own "all"
            // selection being written back, never adopted from a link.
            const restoredOffset = p.get('offset') || undefined;
            const restoredLimitParam = parseLimit(p.get('limit'));
            const currentSavedLimit = storage.getItem('paginationLimit', 0);
            let restoredLimit = currentSavedLimit > 0 ? currentSavedLimit : 500;
            if (restoredLimitParam !== null && restoredLimitParam > 0) {
                restoredLimit = restoredLimitParam;
            } else if (restoredLimitParam === 0 && paginationRef.current.limit === 0) {
                restoredLimit = 0;
            }
            // URL writes that leave the query unchanged (opening or
            // closing the side panel, this list's own pagination replace)
            // must not reset the page or drop the continuation: the
            // fetch effect would not run again to restore nextOffset.
            const queryUnchanged =
                restoredNamespace === namespaceRef.current &&
                restoredNamePattern === namePatternRef.current &&
                JSON.stringify(restoredLabels) === JSON.stringify(labelsRef.current) &&
                restoredOffset === (paginationRef.current.offset || undefined) &&
                restoredLimit === paginationRef.current.limit;
            if (!queryUnchanged) {
                setPagination({
                    offset: restoredOffset,
                    limit: restoredLimit,
                    nextOffset: undefined
                });
            }
        }),
        [history]
    );

    useEffect(() => {
        storage.setItem('options', {labels}, {});
        const params = new URLSearchParams();
        labels?.forEach(label => params.append('label', label));
        if (namePattern) {
            params.append('namePattern', namePattern);
        }
        if (sidePanel) {
            params.append('sidePanel', 'true');
        }
        // Carry the current page in every URL this effect writes: a
        // bookmarked cursor survives the first-render rewrite, a
        // side-panel toggle keeps the page it was opened from, and a
        // filter change (which clears the cursor in onChange) keeps the
        // current page size instead of reverting to an older one. Page
        // changes themselves still replace rather than push (canonical
        // below ignores pagination when matching a restored entry).
        if (pagination.offset) {
            params.append('offset', pagination.offset);
        }
        if (pagination.limit !== undefined && pagination.limit !== null) {
            params.append('limit', pagination.limit.toString());
        }
        // Restoring filters from a Back/Forward entry already matches the
        // URL; pushing again would truncate the forward history.
        const canonical = (search: URLSearchParams) =>
            [...search.entries()]
                // Pagination is not part of the filter identity: page
                // changes must not push history, and a restored entry
                // carrying a cursor still matches its filters.
                .filter(([key]) => key !== 'offset' && key !== 'limit')
                .sort()
                .map(([key, value]) => `${key}=${value}`)
                .join('&');
        const expectedParams = new URLSearchParams(params);
        if (nsUtils.getManagedNamespace() && namespace) {
            expectedParams.set('namespace', namespace);
        }
        // Compare the full path under the configured base href: a suffix
        // match would mistake the all-namespace route for a namespaced one
        // when the base href ends in 'workflow-templates' and that
        // namespace is selected, swallowing the selection without
        // updating the URL. Only a managed namespace keeps the path at
        // the root; otherwise the path namespace must equal the selected
        // namespace.
        const pathNamespace = nsUtils.namespaceFromListPath(location.pathname, uiUrl('workflow-templates'));
        const onListPage = pathNamespace !== null && (nsUtils.getManagedNamespace() ? pathNamespace === '' : pathNamespace === namespace);
        if (!isFirstRender.current && onListPage && canonical(expectedParams) === canonical(new URLSearchParams(location.search))) {
            return;
        }
        (isFirstRender.current ? history.replace : history.push)(
            historyUrl('workflow-templates' + (nsUtils.getManagedNamespace() ? '' : '/{namespace}'), {
                namespace,
                extraSearchParams: params
            })
        );
        isFirstRender.current = false;
    }, [namespace, sidePanel, namePattern, JSON.stringify(labels)]); // structural: [''] and [] must differ
    // Page changes replace the current URL instead of pushing history:
    // a bookmarked cursor is preserved until the user actually changes
    // page, then the URL tracks the in-memory pagination (including
    // First page clearing the cursor).
    useEffect(() => {
        if (!paginationTouchedRef.current) {
            return;
        }
        const params = new URLSearchParams();
        labels?.forEach(label => params.append('label', label));
        if (namePattern) {
            params.append('namePattern', namePattern);
        }
        if (sidePanel) {
            params.append('sidePanel', 'true');
        }
        if (pagination.offset) {
            params.append('offset', pagination.offset);
        }
        if (pagination.limit !== undefined && pagination.limit !== null) {
            params.append('limit', pagination.limit.toString());
        }
        history.replace(
            historyUrl('workflow-templates' + (nsUtils.getManagedNamespace() ? '' : '/{namespace}'), {
                namespace,
                extraSearchParams: params
            })
        );
    }, [pagination.offset, pagination.limit]);
    // internal state
    const [error, setError] = useState<Error>();
    const [templates, setTemplates] = useState<WorkflowTemplate[]>();
    // Tie displayed rows (and errors) to the query that produced them:
    // Back/Forward can change namespace/filters on the mounted list, and
    // rows from the previous scope must not stay clickable while the new
    // request is pending or after it fails.
    const queryKey = JSON.stringify([namespace, labels, namePattern, pagination.offset, pagination.limit]);
    const [templatesQueryKey, setTemplatesQueryKey] = useState<string>();
    const [errorQueryKey, setErrorQueryKey] = useState<string>();
    const currentTemplates = templatesQueryKey === queryKey ? templates : undefined;
    const currentError = errorQueryKey === queryKey ? error : undefined;
    useEffect(() => {
        // Ignore completions from superseded requests (e.g. an earlier
        // history entry) so they cannot overwrite the current view.
        let cancelled = false;
        services.workflowTemplate
            .list(namespace, labels, namePattern, pagination)
            .then(list => {
                if (cancelled) {
                    return;
                }
                setPagination(prev => ({...prev, nextOffset: list.metadata.continue}));
                setTemplates(list.items || []);
                setTemplatesQueryKey(queryKey);
                setError(null);
                setErrorQueryKey(queryKey);
            })
            .catch(newError => {
                if (!cancelled) {
                    setError(newError);
                    setErrorQueryKey(queryKey);
                }
            });
        return () => {
            cancelled = true;
        };
    }, [queryKey]); // same identity as the displayed-result key above
    useEffect(() => {
        storage.setItem('paginationLimit', pagination.limit, 0);
    }, [pagination.limit]);

    useCollectEvent('openedWorkflowTemplateList');

    const [storedDisplayISOFormat, setStoredDisplayISOFormat] = useTimestamp(TIMESTAMP_KEYS.WORKFLOW_TEMPLATE_LIST_CREATION);

    return (
        <Page
            title='Workflow Templates'
            toolbar={{
                breadcrumbs: [
                    {title: 'Workflow Templates', path: uiUrl('workflow-templates')},
                    {title: namespace, path: uiUrl('workflow-templates/' + namespace)}
                ],
                actionMenu: {
                    items: [
                        {
                            title: 'Create New Workflow Template',
                            iconClassName: 'fa fa-plus',
                            action: () => setSidePanel(true)
                        }
                    ]
                }
            }}>
            <div className='row'>
                <div className='columns small-12 xlarge-2'>
                    <div>
                        <WorkflowTemplateFilters
                            templates={currentTemplates || []}
                            namespace={namespace}
                            namePattern={namePattern}
                            labels={labels}
                            onChange={(namespaceValue: string, namePatternValue: string, labelsValue: string[]) => {
                                setNamespace(namespaceValue);
                                setNamePattern(namePatternValue);
                                setLabels(labelsValue);
                                setPagination({limit: pagination.limit, offset: undefined}); // new query: drop cursor and stale continuation
                            }}
                        />
                    </div>
                </div>
                <div className='columns small-12 xlarge-10'>
                    <ErrorNotice error={currentError} />
                    {!currentTemplates ? (
                        currentError ? null : (
                            <Loading />
                        )
                    ) : currentTemplates.length === 0 ? (
                        <ZeroState title='No workflow templates'>
                            <p>You can create new templates here or using the CLI.</p>
                            <p>
                                <ExampleManifests />. {learnMore}.
                            </p>
                        </ZeroState>
                    ) : (
                        <>
                            <div className='argo-table-list'>
                                <div className='row argo-table-list__head'>
                                    <div className='columns small-1' />
                                    <div className='columns small-5'>NAME</div>
                                    <div className='columns small-3'>NAMESPACE</div>
                                    <div className='columns small-3'>
                                        CREATED <TimestampSwitch storedDisplayISOFormat={storedDisplayISOFormat} setStoredDisplayISOFormat={setStoredDisplayISOFormat} />
                                    </div>
                                </div>
                                {currentTemplates.map(t => {
                                    return <WorkflowTemplateRow workflow={t} displayISOFormat={storedDisplayISOFormat} key={`{t.metadata.namespace}/${t.metadata.name}`} />;
                                })}
                            </div>
                            <Footnote>
                                <InfoIcon /> Workflow templates are reusable templates you can create new workflows from. <ExampleManifests />. {learnMore}.
                            </Footnote>
                            <PaginationPanel
                                onChange={value => {
                                    paginationTouchedRef.current = true;
                                    setPagination(value);
                                }}
                                pagination={pagination}
                                numRecords={null}
                            />
                        </>
                    )}
                </div>
            </div>
            <SlidingPanel isShown={sidePanel} onClose={() => setSidePanel(false)}>
                <WorkflowTemplateCreator namespace={namespace} onCreate={wf => navigation.goto(uiUrl(`workflow-templates/${wf.metadata.namespace}/${wf.metadata.name}`))} />
            </SlidingPanel>
        </Page>
    );
}
