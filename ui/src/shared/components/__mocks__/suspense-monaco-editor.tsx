import * as React from 'react';

export const SuspenseMonacoEditor = React.forwardRef(function MockMonacoEditor(
    {defaultValue, onChange}: {defaultValue: string; onChange: (text: string) => void},
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    _ref
) {
    return <textarea aria-label='Manifest' defaultValue={defaultValue} onChange={event => onChange(event.target.value)} />;
});
