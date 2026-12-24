import {Checkbox} from 'argo-ui/src/components/checkbox';
import * as React from 'react';
import {useState} from 'react';

import {ResumeTarget} from '../../../shared/resume-targets';

interface ResumeChecklistProps {
    targets: ResumeTarget[];
    initial: ResumeTarget[];
    onChange: (selected: ResumeTarget[]) => void;
}

// The body of the workflow's resume dialog: what is holding the workflow up, for
// the user to tick what the resume releases.
export function ResumeChecklist(props: ResumeChecklistProps) {
    const [selected, setSelected] = useState(props.initial);

    function toggle(target: ResumeTarget) {
        // filtering the targets keeps the selection in their order
        const next = props.targets.filter(t => (t === target) !== selected.includes(t));
        setSelected(next);
        props.onChange(next);
    }

    return (
        <div>
            <p>Select what to resume:</p>
            <ul style={{listStyle: 'none', marginLeft: 0}}>
                {props.targets.map(target => (
                    <li key={target.nodeId || ''} style={{marginBottom: 6}}>
                        <label>
                            <Checkbox checked={selected.includes(target)} onChange={() => toggle(target)} /> {target.label}
                        </label>
                    </li>
                ))}
            </ul>
            {props.targets.some(target => target.nodeId) && <p>A suspend node resumed here gets no output parameters. To supply them, use the node&apos;s own RESUME button.</p>}
        </div>
    );
}
