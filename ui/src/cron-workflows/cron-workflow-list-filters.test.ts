import {cronWorkflowFilterSearchParams, cronWorkflowLabelsFromQueryParams, cronWorkflowNamespaceFromPath, cronWorkflowStatesFromQueryParams} from './cron-workflow-list-filters';

describe('cron workflow list filters', () => {
    describe('namespace from path', () => {
        it('reads the all-namespace and namespaced list paths', () => {
            expect(cronWorkflowNamespaceFromPath('/cron-workflows', '/cron-workflows')).toBe('');
            expect(cronWorkflowNamespaceFromPath('/cron-workflows/', '/cron-workflows')).toBe('');
            expect(cronWorkflowNamespaceFromPath('/cron-workflows/argo', '/cron-workflows')).toBe('argo');
        });

        it('keeps a namespace named cron-workflows', () => {
            expect(cronWorkflowNamespaceFromPath('/cron-workflows/cron-workflows', '/cron-workflows')).toBe('cron-workflows');
        });

        it('is base-href aware', () => {
            // Base href '/cron-workflows/': the list root itself ends in
            // 'cron-workflows', so the all-namespace path has it twice.
            expect(cronWorkflowNamespaceFromPath('/cron-workflows/cron-workflows', '/cron-workflows/cron-workflows')).toBe('');
            expect(cronWorkflowNamespaceFromPath('/cron-workflows/cron-workflows/argo', '/cron-workflows/cron-workflows')).toBe('argo');
            expect(cronWorkflowNamespaceFromPath('/base/cron-workflows', '/base/cron-workflows')).toBe('');
        });

        it('returns null for other routes', () => {
            expect(cronWorkflowNamespaceFromPath('/cron-workflows/argo/my-cron-workflow', '/cron-workflows')).toBeNull();
            expect(cronWorkflowNamespaceFromPath('/workflows/argo', '/cron-workflows')).toBeNull();
        });
    });

    describe('labels from query params', () => {
        it('reads repeated label params', () => {
            expect(cronWorkflowLabelsFromQueryParams(new URLSearchParams('label=app%3Dweb&label=team%3Dcore'))).toEqual(['app=web', 'team=core']);
        });

        it('deduplicates repeated label params', () => {
            expect(cronWorkflowLabelsFromQueryParams(new URLSearchParams('label=app%3Dweb&label=app%3Dweb'))).toEqual(['app=web']);
        });

        it('defaults to no labels', () => {
            expect(cronWorkflowLabelsFromQueryParams(new URLSearchParams())).toEqual([]);
        });
    });

    describe('states from query params', () => {
        it('reads a single state param', () => {
            expect(cronWorkflowStatesFromQueryParams(new URLSearchParams('state=Suspended'))).toEqual(['Suspended']);
        });

        it('reads repeated state params', () => {
            expect(cronWorkflowStatesFromQueryParams(new URLSearchParams('state=Running&state=Suspended'))).toEqual(['Running', 'Suspended']);
        });

        it('deduplicates repeated state params', () => {
            expect(cronWorkflowStatesFromQueryParams(new URLSearchParams('state=Suspended&state=Suspended'))).toEqual(['Suspended']);
        });

        it('reads the explicit none marker as an empty selection', () => {
            expect(cronWorkflowStatesFromQueryParams(new URLSearchParams('state=none'))).toEqual([]);
        });

        it('ignores unknown states and defaults to both', () => {
            expect(cronWorkflowStatesFromQueryParams(new URLSearchParams('state=Deleted'))).toEqual(['Running', 'Suspended']);
            expect(cronWorkflowStatesFromQueryParams(new URLSearchParams())).toEqual(['Running', 'Suspended']);
        });
    });

    describe('filter search params', () => {
        it('serialises labels, a single state and the side panel', () => {
            expect(cronWorkflowFilterSearchParams(['app=web', 'team=core'], ['Running'], true).toString()).toBe('label=app%3Dweb&label=team%3Dcore&state=Running&sidePanel=true');
        });

        it('omits the state when both are selected and marks neither explicitly', () => {
            expect(cronWorkflowFilterSearchParams([], ['Running', 'Suspended'], false).toString()).toBe('');
            expect(cronWorkflowFilterSearchParams(['app=web'], [], false).toString()).toBe('label=app%3Dweb&state=none');
        });
    });
});
