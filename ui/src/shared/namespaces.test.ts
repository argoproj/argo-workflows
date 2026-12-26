import {namespaceFromListPath} from './namespaces';

describe('namespace from list path', () => {
    it('reads the all-namespace and namespaced list paths', () => {
        expect(namespaceFromListPath('/workflow-templates', '/workflow-templates')).toBe('');
        expect(namespaceFromListPath('/workflow-templates/', '/workflow-templates')).toBe('');
        expect(namespaceFromListPath('/workflow-templates/argo', '/workflow-templates')).toBe('argo');
    });

    it('keeps a namespace named like the route segment', () => {
        expect(namespaceFromListPath('/workflow-templates/workflow-templates', '/workflow-templates')).toBe('workflow-templates');
    });

    it('is base-href aware', () => {
        // Base href '/workflow-templates/': the list root itself ends in
        // 'workflow-templates', so the all-namespace path has it twice and
        // must not be mistaken for the namespaced route.
        expect(namespaceFromListPath('/workflow-templates/workflow-templates', '/workflow-templates/workflow-templates')).toBe('');
        expect(namespaceFromListPath('/workflow-templates/workflow-templates/argo', '/workflow-templates/workflow-templates')).toBe('argo');
        expect(namespaceFromListPath('/base/cron-workflows', '/base/cron-workflows')).toBe('');
    });

    it('returns null for other routes', () => {
        expect(namespaceFromListPath('/workflow-templates/argo/my-template', '/workflow-templates')).toBeNull();
        expect(namespaceFromListPath('/workflows/argo', '/workflow-templates')).toBeNull();
    });
});
