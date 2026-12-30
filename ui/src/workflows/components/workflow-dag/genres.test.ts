import {NodeType} from '../../../shared/models';
import {genres} from './genres';

describe('genres', () => {
    // A node whose type is not a genre is always hidden from the graph.
    const nodeTypes: NodeType[] = ['Pod', 'Container', 'Steps', 'StepGroup', 'DAG', 'Retry', 'Skipped', 'TaskGroup', 'Suspend', 'Actor'];
    test.each(nodeTypes)('%s is a genre', nodeType => {
        expect(genres).toHaveProperty(nodeType);
    });
    test('actor steps are shown by default', () => {
        expect(genres.Actor).toBe(true);
    });
});
