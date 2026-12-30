/**
 * @jest-environment jsdom
 */
import {historyUrl} from './history';
import * as nsUtils from './namespaces';

describe('history URL', () => {
    test('namespace', () => {
        expect(historyUrl('foo/{namespace}', {namespace: 'my-ns'})).toBe('/foo/my-ns?');
        expect(nsUtils.getCurrentNamespace()).toBe('my-ns');
    });

    test('path parameter', () => {
        expect(historyUrl('foo/{bar}', {bar: 'baz'})).toBe('/foo/baz?');
    });

    test('null/undefined path parameter', () => {
        expect(historyUrl('foo/{bar}', {bar: null})).toBe('/foo/?');
        expect(historyUrl('foo/{bar}', {})).toBe('/foo/?');
        expect(historyUrl('foo/{bar}/{baz}', {})).toBe('/foo//?');
    });

    test('query parameter', () => {
        expect(historyUrl('foo', {bar: 'baz'})).toBe('/foo?bar=baz');
    });

    test('falsey query parameter', () => {
        expect(historyUrl('foo', {bar: false})).toBe('/foo?');
        expect(historyUrl('foo', {bar: null})).toBe('/foo?');
    });

    test('repeated extra search parameters are preserved', () => {
        const extraSearchParams = new URLSearchParams();
        extraSearchParams.append('label', 'app=web');
        extraSearchParams.append('label', 'team=core');
        extraSearchParams.append('state', 'Running');
        expect(historyUrl('foo', {extraSearchParams})).toBe('/foo?label=app%3Dweb&label=team%3Dcore&state=Running');
    });
});
