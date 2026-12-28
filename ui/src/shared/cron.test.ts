import {getNextScheduledTime} from './cron';

describe('getNextScheduledTime', () => {
    beforeEach(() => {
        jest.useFakeTimers().setSystemTime(new Date('2026-03-07T10:30:15Z'));
    });

    afterEach(() => {
        jest.useRealTimers();
    });

    test('uses UTC when there is no timezone', () => {
        expect(getNextScheduledTime('0 12 * * *', undefined)).toEqual(new Date('2026-03-07T12:00:00Z'));
        expect(getNextScheduledTime('0 12 * * *', '')).toEqual(new Date('2026-03-07T12:00:00Z'));
    });

    test('uses the given timezone', () => {
        expect(getNextScheduledTime('0 12 * * *', 'America/New_York')).toEqual(new Date('2026-03-07T17:00:00Z'));
        expect(getNextScheduledTime('0 12 * * *', 'Asia/Tokyo')).toEqual(new Date('2026-03-08T03:00:00Z'));
    });

    test('returns undefined when the schedule or timezone cannot be parsed', () => {
        expect(getNextScheduledTime('not a schedule', '')).toBeUndefined();
        expect(getNextScheduledTime('0 12 * * *', 'Not/AZone')).toBeUndefined();
    });
});
