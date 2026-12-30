import {fireEvent, render, waitFor} from '@testing-library/react';
import {NotificationType} from 'argo-ui/src/components/notifications/notifications';
import {createMemoryHistory} from 'history';
import React from 'react';

import {Context} from '../../../shared/context';
import {archivalStatus, Workflow} from '../../../shared/models';
import requests from '../../../shared/services/requests';
import {OperationDisabled} from '../../../shared/workflow-operations-map';
import {WorkflowsToolbar} from './workflows-toolbar';

describe('bulk workflow delete', () => {
    const liveURL = 'api/v1/workflows/argo/example?deleteOptions.preconditions.uid=selected-uid';
    const archiveURL = 'api/v1/archived-workflows/selected-uid?namespace=argo';

    afterEach(() => jest.restoreAllMocks());

    function mockDelete(status?: number) {
        return jest.spyOn(requests, 'delete').mockImplementation(url => {
            if (url === liveURL && status) {
                return Promise.reject({status}) as any;
            }
            return Promise.resolve({body: {}}) as any;
        });
    }

    function workflow(name: string, uid: string, persisted = false): Workflow {
        return {
            metadata: {name, namespace: 'argo', uid, labels: persisted ? {[archivalStatus]: 'Persisted'} : {}},
            spec: {entrypoint: 'example', templates: [{name: 'example'}]}
        };
    }

    async function deleteSelected(deleteArchive: boolean, workflows = [workflow('example', 'selected-uid', true)]) {
        const confirm = jest.fn().mockResolvedValueOnce(true).mockResolvedValueOnce(deleteArchive);
        const show = jest.fn();
        const loadWorkflows = jest.fn();
        const {getByRole} = render(
            <Context.Provider value={{popup: {confirm, prompt: jest.fn()}, notifications: {show}, navigation: null, history: createMemoryHistory()}}>
                <WorkflowsToolbar
                    selectedWorkflows={new Map(workflows.map(wf => [wf.metadata.uid, wf]))}
                    disabledActions={{} as OperationDisabled}
                    clearSelection={jest.fn()}
                    loadWorkflows={loadWorkflows}
                />
            </Context.Provider>
        );
        fireEvent.click(getByRole('button', {name: 'DELETE'}));
        await waitFor(() => expect(loadWorkflows).toHaveBeenCalledTimes(1));
        return {show, confirm};
    }

    it('deletes the live copy of a persisted workflow even when keeping its archive record', async () => {
        const request = mockDelete();
        await deleteSelected(false);
        expect(request.mock.calls).toEqual([[liveURL]]);
    });

    it.each([undefined, 404, 409, 403, 500])('deletes the archive independently of the live result (%s)', async status => {
        const request = mockDelete(status);
        const {show} = await deleteSelected(true);
        expect(request.mock.calls).toEqual([[liveURL], [archiveURL]]);
        expect(show.mock.calls.filter(([notification]) => notification.type === NotificationType.Error)).toHaveLength(status === 403 || status === 500 ? 1 : 0);
        expect(show).toHaveBeenCalledWith(expect.objectContaining({type: NotificationType.Success}));
    });

    it.each([404, 409])('ignores an absent live copy when retaining the archive (%s)', async status => {
        const request = mockDelete(status);
        const {show} = await deleteSelected(false);
        expect(request.mock.calls).toEqual([[liveURL]]);
        expect(show).not.toHaveBeenCalledWith(expect.objectContaining({type: NotificationType.Error}));
    });

    it('deletes unlabelled workflows without an archive prompt', async () => {
        const request = mockDelete();
        const {confirm} = await deleteSelected(false, [workflow('example', 'selected-uid')]);
        expect(confirm).toHaveBeenCalledTimes(1);
        expect(request.mock.calls).toEqual([[liveURL]]);
    });

    it('deletes mixed selections even when one live delete fails', async () => {
        const request = mockDelete(403);
        await deleteSelected(true, [workflow('example', 'selected-uid', true), workflow('other', 'other-uid')]);
        expect(request.mock.calls).toEqual([[liveURL], [archiveURL], ['api/v1/workflows/argo/other?deleteOptions.preconditions.uid=other-uid']]);
    });
});

describe('bulk workflow resume', () => {
    afterEach(() => jest.restoreAllMocks());

    it("lifts each selected workflow's suspension and says that suspend nodes keep waiting", async () => {
        const send = jest.fn().mockResolvedValue({body: {}});
        const put = jest.spyOn(requests, 'put').mockReturnValue({send} as any);
        const confirm = jest.fn().mockResolvedValue(true);
        const loadWorkflows = jest.fn();
        const workflows = ['first', 'second'].map(name => ({metadata: {name, namespace: 'argo', uid: name}, spec: {suspend: true}}) as Workflow);
        const {getByRole} = render(
            <Context.Provider value={{popup: {confirm, prompt: jest.fn()}, notifications: {show: jest.fn()}, navigation: null, history: createMemoryHistory()}}>
                <WorkflowsToolbar
                    selectedWorkflows={new Map(workflows.map(wf => [wf.metadata.uid, wf]))}
                    disabledActions={{} as OperationDisabled}
                    clearSelection={jest.fn()}
                    loadWorkflows={loadWorkflows}
                />
            </Context.Provider>
        );
        fireEvent.click(getByRole('button', {name: 'RESUME'}));
        await waitFor(() => expect(loadWorkflows).toHaveBeenCalledTimes(1));

        expect(confirm).toHaveBeenCalledWith('Confirm', expect.stringContaining('Suspend nodes keep waiting'));
        expect(put.mock.calls).toEqual([['api/v1/workflows/argo/first/resume'], ['api/v1/workflows/argo/second/resume']]);
        expect(send.mock.calls).toEqual([[{workflow: true}], [{workflow: true}]]);
    });
});
