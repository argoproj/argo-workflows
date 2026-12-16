import * as React from 'react';
import {useState} from 'react';

import {ANNOTATION_DESCRIPTION, ANNOTATION_TITLE} from '../../annotations';
import {SuspenseReactMarkdownGfm} from '../suspense-react-markdown-gfm';

require('./key-value-editor.scss');

type KeyValues = Record<string, string>;
type Entry = [string, string];

interface KeyValueEditorProps {
    keyValues: KeyValues;
    onChange: (value: KeyValues) => void;
    hide?: (key: string) => boolean;
    source?: string;
}

// Submit options are an ordered list and may contain the same name more than once.
interface ParameterListProps {
    entries: Entry[];
    onEntriesChange: (entries: Entry[]) => void;
    draft: Entry;
    onDraftChange: (draft: Entry) => void;
}

export function KeyValueEditor(props: KeyValueEditorProps | ParameterListProps) {
    const [localDraft, setLocalDraft] = useState<Entry>(['', '']);
    const isParameterList = 'entries' in props;
    const entries = isParameterList ? props.entries : Object.entries(props.keyValues || {}).filter(([key]) => !props.hide || !props.hide(key));
    const [name, value] = isParameterList ? props.draft : localDraft;
    const setDraft = isParameterList ? props.onDraftChange : setLocalDraft;
    const canAdd = !!name && (isParameterList || !!value);
    const buttonClass = isParameterList ? 'argo-button argo-button--short' : undefined;

    function deleteItem(key: string, index: number) {
        if (isParameterList) {
            props.onEntriesChange(entries.filter((_, i) => i !== index));
        } else {
            const next = {...props.keyValues};
            delete next[key];
            props.onChange(next);
        }
    }

    function addItem() {
        if (!canAdd) {
            return;
        }
        if (isParameterList) {
            props.onEntriesChange([...entries, [name, value]]);
        } else {
            props.onChange({...props.keyValues, [name]: value});
        }
        setDraft(['', '']);
    }

    return (
        <>
            {entries.map(([k, v], i) => (
                <div className='row white-box__details-row' key={isParameterList ? i : k}>
                    <div className='columns small-4'>{k}</div>
                    <div className='columns small-6 markdown-rows-name'>
                        {!isParameterList && props.source === 'annotations' && [ANNOTATION_DESCRIPTION, ANNOTATION_TITLE].indexOf(k) !== -1 ? (
                            <SuspenseReactMarkdownGfm markdown={v} />
                        ) : (
                            v
                        )}
                    </div>
                    <div className='columns small-2'>
                        <button
                            type='button'
                            className={buttonClass}
                            aria-label={isParameterList ? `Remove parameter ${i + 1} (${k})` : `Remove ${k}`}
                            onClick={() => deleteItem(k, i)}>
                            {isParameterList ? 'Remove' : <i className='fa fa-times-circle' />}
                        </button>
                    </div>
                </div>
            ))}
            {isParameterList && (
                <div style={{marginTop: 14}}>
                    <label>Add a parameter</label>
                </div>
            )}
            <div
                className='row white-box__details-row'
                onKeyDown={e => {
                    if (e.key === 'Enter' && !e.nativeEvent.isComposing) {
                        e.preventDefault();
                        addItem();
                    }
                }}>
                <div className='columns small-4'>
                    <input
                        className='argo-field'
                        aria-label={isParameterList ? 'Parameter name' : 'Name'}
                        aria-invalid={isParameterList && !name && !!value}
                        value={name}
                        onChange={e => setDraft([e.target.value, value])}
                        placeholder='Name...'
                    />
                </div>
                <div className='columns small-6'>
                    <input
                        className='argo-field'
                        aria-label={isParameterList ? 'Parameter value' : 'Value'}
                        value={value}
                        onChange={e => setDraft([name, e.target.value])}
                        placeholder='Value...'
                    />
                </div>
                <div className='columns small-2'>
                    <button type='button' className={buttonClass} aria-label={isParameterList ? 'Add a parameter' : 'Add'} disabled={!canAdd} onClick={addItem}>
                        {isParameterList ? 'Add' : <i className='fa fa-plus-circle' />}
                    </button>
                </div>
            </div>
        </>
    );
}
