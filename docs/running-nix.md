# Try Argo using Nix

Nix is a package manager / build tool which focuses on reproducible build environments.
Argo Workflows has some basic support for Nix which is enough to get Argo Workflows up and running with minimal effort.
Here are the steps to follow:

  1. Modify your hosts file and set up a Kubernetes cluster according to [Running Locally](running-locally.md). Don't worry about the other instructions.
  2. Install [`Nix`](https://nixos.org/download.html).
  3. Install [`devenv`](https://devenv.sh/getting-started/)
  4. Enable nix flakes add the line `experimental-features = nix-command flakes` in either `~/.config/nix/nix.conf` (local install) or `/etc/nix/nix.conf` (global install).
  5. Run `devenv up`.

## Warning

This is still bare-bones at the moment, any feature in the Makefile not mentioned here is excluded for now.
In practice, this means that only a `make start` equivalent is supported at the moment.
As an additional caveat, there are no LDFlags set in the build; as a result the UI will show `0.0.0-unknown` for the version.

## How do I upgrade a dependency?

The `toolVersions` set in `dev/nix/flake.nix` holds the version of each development tool.
It is the single source of these versions.
The Makefile and `.readthedocs.yml` read the versions from it.
The Go version comes from the `go` directive in `go.mod`.

CI jobs get each tool from the `ci` shell in `dev/nix/flake.nix`, through `.github/actions/setup-nix`.
The Windows unit tests are the exception.
Nix does not run on Windows, so that job gets Go from `actions/setup-go`, with the version in `go.mod`.

To change the version of a tool:

  1. Change its entry in `toolVersions`.
  2. Run `nix shell nixpkgs#bash nixpkgs#gnused --command dev/nix/update-hashes.sh`.
     The script needs bash 4 and GNU `sed`, which macOS does not have.
     Do not run it in the `ci` shell: that shell does not build while a hash is stale.
     The script builds each fetch of the tools in `dev/nix`, and writes the correct hash into the `.nix` files.
  3. Commit `dev/nix/flake.nix`.

Renovate changes the entries in `toolVersions`.
On Renovate branches, a workflow runs `dev/nix/update-hashes.sh` and commits the hashes.

The other tools, such as `tilt`, `cspell`, `protobuf` and `kubectl`, come from nixpkgs.
Their versions follow `dev/nix/flake.lock`.
To upgrade them, run `nix flake update nixpkgs --flake ./dev/nix` and commit `dev/nix/flake.lock`.
Renovate updates `dev/nix/flake.lock` each week.
When `protobuf` changes, run `make codegen` in the `ci` shell, because `protoc` writes its version into the `*.pb.go` files.
The `tilt` and `cspell` entries in `toolVersions` are only for the Makefile's install without Nix.
