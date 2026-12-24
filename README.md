# mosdns-router

[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/moseasyer/mosdns-router-ng3)

A loopback-only DNS router for a Linux machine, with a domestic/foreign split, a
DNSCrypt foreign resolver, and a CDN address selector. Nothing this package binds
is reachable from another host.

## Routing priority

The router has two DNS branches, with this priority on its main listener:

1. A name in `/etc/mosdns/force-foreign-domains.txt` goes to the foreign resolver,
   even if it also appears in the China domain list.
2. Otherwise, a name on the pinned China domain list goes to the DNS servers the
   machine's DHCP lease published.
3. Every other name goes to the foreign resolver by default.

The shipped force-foreign file contains comments only, so the override is off
until an operator adds rules. It uses MOSDNS `domain_set` expressions, one per
line: `domain:example.com` matches the domain and its subdomains, while
`full:example.com` matches only that exact name. This file controls DNS routing,
not ECH; add a name separately to `force-ech-domains.txt` if ECH rewriting is
also required.

There is no fallback between domestic and foreign routes: a foreign query that
cannot be answered fails, and is never re-asked inside the network the user is
leaving.

## Fixed loopback addresses

| Address | Transport | Purpose |
| --- | --- | --- |
| `127.0.0.1:53` | UDP and TCP | The machine's main DNS entry point. |
| `127.0.0.1:15352` | UDP and TCP | Domestic-only entry point; every query goes to the domestic branch. |
| `127.0.0.1:15353` | TCP | The DNSCrypt resolver used by the foreign branch. |
| `127.0.0.1:15354` | HTTP | Control API used by `mosdns-cdnctl`, including the foreign-cache flush. |

The domestic entry point exists for a client that must use the domestic
resolvers even when the name it asks for is not on the China list. The fixed
address is stable across DHCP changes and across restarts.

The router's generated documents are the output of `mosdns-cdnctl render` for
`/etc/mosdns/policy.yaml`. Edit the policy and re-render; do not edit the
generated pair.

## Installation

Builds are published as Debian packages on the
[releases page](https://github.com/moseasyer/mosdns-router-ng3/releases). Install
the package for this machine's architecture with:

```sh
sudo apt install ./mosdns-router_<version>_<arch>.deb
```

`apt` pulls the package's dependencies and runs the install transaction, which
backs up the active NetworkManager connection and points the machine at
`127.0.0.1` only after the local resolver has answered a real query. Uninstall
restores what the install recorded.

### Verifying a release

The `.deb` is built by the `build-deb` workflow on GitHub-hosted runners. Each
build signs a SLSA build provenance attestation for the package, and each release
is immutable and carries a GitHub release attestation plus a `SHA256SUMS` file.
Download the `.deb` and `SHA256SUMS` from the release page, then check them with
the [GitHub CLI](https://cli.github.com/) (2.81 or newer):

```sh
repo=moseasyer/mosdns-router-ng3
tag=v0.5.5
deb=mosdns-router_0.5.5_amd64.deb

gh release verify "$tag" --repo "$repo"
gh release verify-asset "$tag" "$deb" --repo "$repo"
gh attestation verify "$deb" \
  --repo "$repo" \
  --signer-workflow "$repo/.github/workflows/build-deb.yml" \
  --source-ref refs/heads/master \
  --deny-self-hosted-runners
sha256sum -c SHA256SUMS
```

`gh release verify` proves the tag and assets are the ones GitHub recorded for the
release. `gh attestation verify` proves the package was built by this repository's
`build-deb` workflow on a GitHub-hosted runner; add
`--source-digest <commit>` (the `Built from` value in the release notes) to pin the
source commit explicitly. `sha256sum -c` catches a damaged download. If any check
fails, do not install the file.

See `man 8 mosdns-router`, `man 1 mosdns-cdnctl`, and the comments in
`/etc/mosdns/policy.yaml`, `/etc/mosdns/force-foreign-domains.txt`,
`/etc/mosdns/force-ech-domains.txt` and
`/etc/mosdns/cloudflare-probe-domains.txt` for operator-facing details. The
force-foreign list controls DNS routing; the force-ECH list controls ECH rewriting;
the Cloudflare probe list controls which additional hostnames the CDN optimizer
verifies.

## Building and testing

The build requires Go 1.25.8 exactly, plus the prerequisites listed at the top of
the `Makefile`. The same file documents how to seed the pinned DNSCrypt source
archive.

```sh
make verify
```

runs the Go, bridge, installer and package gates.
