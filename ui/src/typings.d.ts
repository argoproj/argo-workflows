declare let SYSTEM_INFO: {version: string};

declare module 'swagger-ui-react/swagger-ui.css';

// Mirror the Yarn aliases until argo-ui's log viewer imports the scoped packages.
declare module 'xterm' {
    export {Terminal} from '@xterm/xterm';
}

declare module 'xterm-addon-fit' {
    export {FitAddon} from '@xterm/addon-fit';
}

// TODO: remove this once we've updated to TS v5.1+ (c.f. https://github.com/microsoft/TypeScript/issues/49231#issuecomment-1137251612)
declare namespace Intl {
    type Key = 'calendar' | 'collation' | 'currency' | 'numberingSystem' | 'timeZone' | 'unit';

    function supportedValuesOf(input: Key): string[];
}
