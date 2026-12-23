Description: Add `argo auth login` to log in to an SSO Argo Server from the CLI
Authors: [Ereli Eran](https://github.com/eeran-cs)
Component: CLI
Issues: 17486 14411

`argo auth login` opens your browser at the Argo Server's SSO login page and, after you confirm in the browser, receives the token on a loopback port encrypted to a key that only the CLI holds.
Use `argo auth login --paste` when your browser runs on another machine or with an older Argo Server: you sign in, click **Copy to clipboard** on the User Info page, and paste at the prompt.
The CLI saves the token per Argo Server (scheme, exact `--argo-server` value including port, and base href) and uses it when `ARGO_TOKEN` and explicit auth flags aren't set, so `argo auth token` gives other tools your SSO identity.
`argo auth logout` deletes the locally saved token.
