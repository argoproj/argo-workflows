import {fireEvent, render} from '@testing-library/react';
import React from 'react';

import {ObjectEditor} from './object-editor';

jest.mock('./suspense-monaco-editor');

describe('ObjectEditor', () => {
    const value = {foo: 'bar', baz: 123};
    const text = JSON.stringify(value, null, 2);

    it('calls onLangChange with the opposite language when toggle is clicked', () => {
        const onLangChange = jest.fn();
        const onChange = jest.fn();

        const {getByRole} = render(<ObjectEditor value={value} text={text} lang='json' onLangChange={onLangChange} onChange={onChange} />);

        const toggle = getByRole('button', {name: /JSON\s*\/\s*YAML/});
        expect(toggle).toBeInTheDocument();

        toggle.click();
        expect(onLangChange).toHaveBeenCalledWith('yaml');
    });

    it('renders a navigation button for each key in the object', () => {
        const onLangChange = jest.fn();
        const onChange = jest.fn();

        const {getByRole} = render(<ObjectEditor value={value} text={text} lang='json' onLangChange={onLangChange} onChange={onChange} />);

        expect(getByRole('button', {name: 'foo'})).toBeInTheDocument();
        expect(getByRole('button', {name: 'baz'})).toBeInTheDocument();
    });

    it('calls onChange when editor text changes', () => {
        const onLangChange = jest.fn();
        const onChange = jest.fn();

        const {getByRole} = render(<ObjectEditor value={value} text={text} lang='json' onLangChange={onLangChange} onChange={onChange} />);

        const editor = getByRole('textbox', {name: 'Manifest'});
        const updated = JSON.stringify({...value, foo: 'baz'}, null, 2);

        fireEvent.change(editor, {target: {value: updated}});

        expect(onChange).toHaveBeenCalledWith(updated);
    });
});
