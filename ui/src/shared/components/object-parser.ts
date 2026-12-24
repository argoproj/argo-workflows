import YAML from 'yaml';

export type Lang = 'json' | 'yaml';

// Default is YAML 1.2, but Kubernetes uses YAML 1.1, which leads to subtle bugs.
// See https://github.com/argoproj/argo-workflows/issues/12205#issuecomment-2111572189
const yamlVersion = '1.1';

export function parse<T>(value: string): T {
    if (value.startsWith('{')) {
        return JSON.parse(value);
    }
    return YAML.parse(value, {version: yamlVersion, strict: false}) as T;
}

/** A cleared or unfinished draft can parse to null, a string or an array; editors only accept a mapping. */
export function asObject<T>(value: T): T | null {
    return value && typeof value === 'object' && !Array.isArray(value) ? value : null;
}

export function stringify<T>(value: T, type: Lang) {
    return type === 'yaml' ? YAML.stringify(value, {aliasDuplicateObjects: false, version: yamlVersion, strict: false}) : JSON.stringify(value, null, '  ');
}
