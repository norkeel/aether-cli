# norkeel

The Norkeel command-line tool. It manages Kubernetes clusters, node pools,
their authorized networks and kubeconfigs over the same API the Bridge and the
Terraform/OpenTofu provider use.

## Install

Download the archive for your system from the
[releases page](https://github.com/norkeel/aether-cli/releases), check it
against `norkeel_<version>_SHA256SUMS`, and put `norkeel` on your `PATH`.

```sh
# macOS on Apple silicon, for example
tar -xzf norkeel_0.1.0_darwin_arm64.tar.gz norkeel
sudo mv norkeel /usr/local/bin/
norkeel --version
```

The binaries are not yet signed with an Apple Developer ID. If macOS refuses to
open one downloaded with a browser, remove the quarantine flag once:
`xattr -d com.apple.quarantine /usr/local/bin/norkeel`. (A download made with
`curl` is not quarantined.)

Archives are built for Linux (static, any distribution), macOS and Windows, on
amd64 and arm64.

To build from source with Rust 1.88 or later:
`cargo install --locked --git https://github.com/norkeel/aether-cli` installs
`norkeel` into `~/.cargo/bin`.

## Sign in

Create an API token in the Bridge under **Settings → API Tokens**, then:

```sh
norkeel auth login              # paste the token at the prompt (not echoed)
norkeel auth status
```

In scripts and CI, set `NORKEEL_API_TOKEN` instead, or pipe the token in:
`norkeel auth login --with-token < token.txt`.

The token is saved in `~/.config/norkeel/config.json` on Linux,
`~/Library/Application Support/norkeel/config.json` on macOS and
`%AppData%\norkeel\config.json` on Windows, readable by you only (mode 0600).
`norkeel auth logout` removes it from that file; the token itself stays valid
until you revoke it in the Bridge.

## Use

```sh
norkeel regions
norkeel versions
norkeel clusters create web --region hel1 --version 1.33 --wait
norkeel nodepools create default -c web --vcpus 2 --memory 4 --disk 40 --nodes 2 --wait
norkeel kubeconfig web -f ~/.kube/web.yaml
KUBECONFIG=~/.kube/web.yaml kubectl get nodes

norkeel network allow web 203.0.113.7       # a bare address is taken as /32
norkeel nodepools scale default -c web --nodes 3
norkeel clusters upgrade web --to 1.34 --wait
norkeel clusters rotate-kubeconfig web --wait
norkeel clusters delete web                  # asks you to type the name; --yes in scripts
```

Every command takes `-o json` or `-o yaml` for scripts, and `--help`.

A cluster is private unless created with `--public-endpoint` (billed, and
cannot be changed later). `norkeel kubeconfig` reaches a private cluster
through the Norkeel API, with a new token pinned to that cluster; a public
cluster gets its admin kubeconfig unless you pass `--via-api`.

An admin kubeconfig works until it expires, also for somebody who has left the
organization. `norkeel clusters rotate-kubeconfig` gives the cluster a new one
and stops the ones downloaded before, except those from before Norkeel offered
rotation.

## Settings

| Setting      | Flag         | Environment               | Default                   |
|--------------|--------------|---------------------------|---------------------------|
| API endpoint | `--endpoint` | `NORKEEL_ENDPOINT`        | `https://api.norkeel.com` |
| Organization | `--org`      | `NORKEEL_ORGANIZATION_ID` | the token's only one      |
| API token    |              | `NORKEEL_API_TOKEN`       | the saved token           |
| Settings file|              | `NORKEEL_CONFIG`          | see *Sign in*             |

A flag wins over the environment, which wins over the settings file.
`norkeel orgs use <slug>` saves a default organization.

`auth login` saves the token together with the endpoint it was checked
against, so `norkeel --endpoint https://dev.api.norkeel.com auth login` points
the CLI at another environment. The saved token is only ever sent to that
endpoint: with `--endpoint` or `NORKEEL_ENDPOINT` set to another one, sign in
again or set `NORKEEL_API_TOKEN`.

The token is only ever sent over https (plain http is accepted for
`localhost` only, for a local API). TLS offers the hybrid post-quantum key
exchange X25519MLKEM768 first, and checks the server's certificate against the
operating system's trust store.

## Develop

The CLI is written in Rust (edition 2024, Rust 1.88 or later).

```sh
cargo fmt --check
cargo clippy --all-targets -- -D warnings
cargo test
```

The tests run every command against an in-memory fake of the API
(`tests/cli/`), and `tests/spec.rs` checks the field names in `src/models.rs`
against `api/openapi.yaml`, which is vendored from `norkeel/aether-api` at the
commit in `OPENAPI_REF`; `scripts/fetch-openapi.sh <sha>` moves it.

Releases: push a `vX.Y.Z` tag; the Release workflow builds the archives on
native runners for each system and publishes them, with
`norkeel_<version>_SHA256SUMS`, on the GitHub release.

## License

Copyright 2026 Norkeel. Licensed under the [Apache License, Version 2.0](LICENSE).

Each release archive also carries `THIRD-PARTY-LICENSES.txt`, the licenses of
the crates (and, on Linux, musl libc) built into the binary, written by
`scripts/third-party-licenses.py`.
