import {fireEvent, render, screen} from '@testing-library/react';
import React from 'react';

import {ResumeTarget} from '../../../shared/resume-targets';
import {ResumeChecklist} from './resume-checklist';

const suspension: ResumeTarget = {label: 'Workflow suspension'};
const approve: ResumeTarget = {nodeId: 'a', label: 'approve'};
const signOff: ResumeTarget = {nodeId: 'b', label: 'sign-off'};

const checkbox = (name: string) => screen.getByRole('checkbox', {name}) as HTMLInputElement;

describe('ResumeChecklist', () => {
    it('lists every target, ticking only the initial selection', () => {
        render(<ResumeChecklist targets={[suspension, approve, signOff]} initial={[approve]} onChange={jest.fn()} />);
        expect(screen.getAllByRole('checkbox')).toHaveLength(3);
        expect(checkbox('Workflow suspension').checked).toBe(false);
        expect(checkbox('approve').checked).toBe(true);
        expect(checkbox('sign-off').checked).toBe(false);
    });

    it('reports the selection in the order of the targets, however it was ticked', () => {
        const onChange = jest.fn();
        render(<ResumeChecklist targets={[suspension, approve, signOff]} initial={[]} onChange={onChange} />);
        fireEvent.click(checkbox('sign-off'));
        fireEvent.click(checkbox('Workflow suspension'));
        fireEvent.click(checkbox('approve'));
        fireEvent.click(checkbox('sign-off'));
        expect(onChange.mock.calls).toEqual([[[signOff]], [[suspension, signOff]], [[suspension, approve, signOff]], [[suspension, approve]]]);
        expect(checkbox('sign-off').checked).toBe(false);
    });

    it('only mentions output parameters when a suspend node is offered', () => {
        const {rerender} = render(<ResumeChecklist targets={[suspension]} initial={[suspension]} onChange={jest.fn()} />);
        expect(screen.queryByText(/output parameters/)).toBeNull();
        rerender(<ResumeChecklist targets={[suspension, approve]} initial={[]} onChange={jest.fn()} />);
        expect(screen.queryByText(/output parameters/)).not.toBeNull();
    });
});
