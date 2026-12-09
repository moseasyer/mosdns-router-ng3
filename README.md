# mosdns-router

[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/moseasyer/mosdns-router-ng3)

A loopback-only DNS router for a Linux machine, with a domestic/foreign split, a
DNSCrypt foreign resolver, and a CDN address selector. Nothing this package binds
is reachable from another host.

## The two branches

There are two and there is no third:

- A name on the pinned China domain list is resolved by the DNS servers the
  machine's DHCP lease published.
- Every other name is resolved by the loopback DNSCrypt resolver over TCP.

There is no fallback between them: a foreign query that cannot be answered fails,
and is never re-asked inside the network the user is leaving.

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

See `man 8 mosdns-router`, `man 1 mosdns-cdnctl`, and the comments in
`/etc/mosdns/policy.yaml` and `/etc/mosdns/force-ech-domains.txt` for the
operator-facing details, including the force-ECH exact and subdomain forms.

## Building and testing

The build requires Go 1.25.8 exactly, plus the prerequisites listed at the top of
the `Makefile`. The same file documents how to seed the pinned DNSCrypt source
archive.

```sh
make verify
```

runs the Go, bridge, installer and package gates.
