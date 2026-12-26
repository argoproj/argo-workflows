// Namespace from a list pathname, given the list root path including any
// base href (e.g. '/cron-workflows' or '/base/cron-workflows'). Returns ''
// for the all-namespace list, the namespace for a namespaced list, and
// null for any other route. Matching against the known root keeps both a
// namespace named 'cron-workflows' and a base href ending in
// 'cron-workflows' unambiguous.
export function cronWorkflowNamespaceFromPath(pathname: string, listRoot: string): string | null {
    const path = pathname.replace(/\/+$/, '');
    const root = listRoot.replace(/\/+$/, '');
    if (path === root) {
        return '';
    }
    if (path.startsWith(root + '/')) {
        const namespace = path.slice(root.length + 1);
        return namespace && !namespace.includes('/') ? namespace : null;
    }
    return null;
}

export function cronWorkflowLabelsFromQueryParams(queryParams: URLSearchParams): string[] {
    return [...new Set(queryParams.getAll('label'))];
}

export function cronWorkflowStatesFromQueryParams(queryParams: URLSearchParams): string[] {
    // An explicit 'none' marker restores an empty selection; an absent
    // state param defaults to both selected.
    if (queryParams.getAll('state').includes('none')) {
        return [];
    }
    const states = [...new Set(queryParams.getAll('state').filter(state => state === 'Running' || state === 'Suspended'))];
    return states.length > 0 ? states : ['Running', 'Suspended']; // check all by default
}

export function cronWorkflowFilterSearchParams(labels: string[], states: string[], sidePanel: boolean): URLSearchParams {
    const params = new URLSearchParams();
    labels.forEach(label => params.append('label', label));
    // Only a single selected state narrows the list; both shows everything
    // and is the default, while neither needs an explicit marker so it can
    // be restored distinctly from both.
    if (states.length === 1) {
        params.append('state', states[0]);
    } else if (states.length === 0) {
        params.append('state', 'none');
    }
    if (sidePanel) {
        params.append('sidePanel', 'true');
    }
    return params;
}
