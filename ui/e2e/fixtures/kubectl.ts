import {execFile} from 'child_process';

/**
 * Runs kubectl, feeding it `input` on stdin, and returns its stdout. For the
 * few things argo-server's API cannot do; it uses the same kubeconfig as
 * resolving the token does (see auth.ts).
 */
export function kubectl(args: string[], input?: string): Promise<string> {
    return new Promise((resolve, reject) => {
        const child = execFile('kubectl', args, {encoding: 'utf-8'}, (err, stdout, stderr) => {
            if (err) {
                reject(new Error(`kubectl ${args.join(' ')} failed: ${stderr.trim() || err.message}`));
                return;
            }
            resolve(stdout.trim());
        });
        child.stdin?.end(input);
    });
}
