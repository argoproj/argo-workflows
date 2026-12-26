export function cronWorkflowLabelsFromQueryParams(queryParams: URLSearchParams): string[] {
    return [...new Set(queryParams.getAll('label'))];
}

export function cronWorkflowStatesFromQueryParams(queryParams: URLSearchParams): string[] {
    const states = [...new Set(queryParams.getAll('state').filter(state => state === 'Running' || state === 'Suspended'))];
    return states.length > 0 ? states : ['Running', 'Suspended']; // check all by default
}

export function cronWorkflowFilterSearchParams(labels: string[], states: string[], sidePanel: boolean): URLSearchParams {
    const params = new URLSearchParams();
    labels.forEach(label => params.append('label', label));
    // Only a single selected state narrows the list; both (or neither) shows everything.
    if (states.length === 1) {
        params.append('state', states[0]);
    }
    if (sidePanel) {
        params.append('sidePanel', 'true');
    }
    return params;
}
