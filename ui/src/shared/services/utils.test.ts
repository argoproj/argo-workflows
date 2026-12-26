import {queryParams} from './utils';

describe('queryParams', () => {
    test('encodes the assembled label selector as a single query value', () => {
        expect(queryParams({labels: ['app=web&listOptions.limit=1', 'team=core']})).toEqual(['listOptions.labelSelector=app%3Dweb%26listOptions.limit%3D1%2Cteam%3Dcore']);
    });

    test('encodes other user-controlled values', () => {
        expect(queryParams({namePattern: 'a&listOptions.limit=1', pagination: {offset: 'a+b', limit: 500}})).toEqual([
            'listOptions.continue=a%2Bb',
            'listOptions.limit=500',
            'namePattern=a%26listOptions.limit%3D1'
        ]);
    });
});
