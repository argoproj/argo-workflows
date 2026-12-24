import * as React from 'react';
import {useState} from 'react';

import {ANNOTATION_DESCRIPTION, ANNOTATION_TITLE} from '../../annotations';
import {SuspenseReactMarkdownGfm} from '../suspense-react-markdown-gfm';
import {TextInput} from '../text-input';

require('./key-value-editor.scss');

interface KeyValues {
    [key: string]: string;
}

interface KeyValueEditorProps {
    keyValues: KeyValues;
    onChange: (value: KeyValues) => void;
    hide?: (key: string) => boolean;
    source?: string;
    allowEmptyValue?: boolean;
}

export function KeyValueEditor({onChange, keyValues = {}, hide, source, allowEmptyValue}: KeyValueEditorProps) {
    const [name, setName] = useState('');
    const [value, setValue] = useState('');

    const canAdd = !!name && (allowEmptyValue || !!value);

    function deleteItem(k: string) {
        const next = {...keyValues};
        delete next[k];
        onChange(next);
    }
    function addItem() {
        if (!canAdd) {
            return;
        }
        onChange({...keyValues, [name]: value});
        setName('');
        setValue('');
    }

    return (
        <>
            {Object.entries(keyValues)
                .filter(([k]) => hide === undefined || !hide(k))
                .map(([k, v]) => (
                    <div className='row white-box__details-row' key={k}>
                        <div className='columns small-4'>{k}</div>
                        <div className='columns small-6 markdown-rows-name'>
                            {source == 'annotations' && [ANNOTATION_DESCRIPTION, ANNOTATION_TITLE].indexOf(k) !== -1 ? <SuspenseReactMarkdownGfm markdown={v} /> : v}
                        </div>
                        <div className='columns small-2'>
                            <button type='button' aria-label={`Remove ${k}`} onClick={() => deleteItem(k)}>
                                <i className='fa fa-times-circle' />
                            </button>
                        </div>
                    </div>
                ))}
            <div
                className='row white-box__details-row'
                onKeyPress={e => {
                    if (e.key === 'Enter' && !e.nativeEvent.isComposing) {
                        e.preventDefault();
                        addItem();
                    }
                }}>
                <div className='columns small-4'>
                    <TextInput value={name} onChange={setName} placeholder='Name...' />
                </div>
                <div className='columns small-6'>
                    <TextInput value={value} onChange={setValue} placeholder='Value...' />
                </div>
                <div className='columns small-2'>
                    <button type='button' aria-label='Add' disabled={!canAdd} onClick={addItem}>
                        <i className='fa fa-plus-circle' />
                    </button>
                </div>
            </div>
        </>
    );
}
