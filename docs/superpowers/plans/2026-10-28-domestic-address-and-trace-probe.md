# Domestic Fixed Address and `/cdn-cgi/trace` Identity Probe Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give the domestic branch a fixed loopback address (`127.0.0.1:15352`), and make the Cloudflare identity proof ask each candidate for `https://<hostname>/cdn-cgi/trace` and accept it unless the body contains `error` (case-insensitive), instead of requiring a specific status and body digest.

**Architecture:** Both changes are downstream of existing single-source-of-truth functions. The domestic listener is two more rendered `udp_server`/`tcp_server` entries whose `entry` is `cn_path`; the address is one exported constant so tests, docs and the installer agree. The identity proof adds one profile field (`body_must_not_contain`) checked by the existing bounded body reader; `ExpectedStatus` becomes optional so the trace profile is held to the body rule rather than to a status the operator did not ask for. `identityPath` changes from `/` to `/cdn-cgi/trace`, and the health check keeps GET for a profile that names a body rule because a HEAD has no body to inspect.

**Tech Stack:** Go 1.25, MOSDNS v5.3.4, `internal/mosdnsconfig`, `internal/prober`, `internal/candidate`, `internal/health`, Python installer tests, systemd package.

**Spec:** The user's message of 2026-10-28 (this session), items 1, 2, 4 and 5. There is no separate spec document; this plan records the decisions and the exact acceptance criteria.

## Global Constraints

- Do not use Aliyun mirrors for any download (user instruction, still in force).
- The domestic address is exactly `127.0.0.1:15352`, on UDP and TCP.
- The trace URL is exactly `https://<hostname>/cdn-cgi/trace`; the only response-body rule is "does not contain `error`", matched case-insensitively.
- The TLS certificate is still verified for the profile hostname; the connection still goes to the candidate address, never to a resolved name.
- `configs/mosdns.yaml` and `configs/policy.yaml` are generated files; regenerate, never hand-edit.
- Version bump: `0.4.0` -> `0.5.0` (new behaviour, no breaking state change).
- Release must be the exact `build-deb` artifact promoted by `publish-release`; verify sha256 equality.
- Keep `gofmt`, `go vet`, `go build ./...`, `go test ./...`, installer tests and bridge tests green.

## File Structure

- `internal/mosdnsconfig/render.go` — domestic listener constant, tags, rendering, collision checks.
- `internal/mosdnsconfig/render_test.go`, `internal/mosdnsconfig/domestic_routing_test.go` — render and routing assertions.
- `internal/candidate/cloudfront.go` — `ProbeProfile.BodyMustNotContain`, validation, helpers.
- `internal/prober/http.go` — body rule reader, optional status.
- `internal/prober/prober_test.go` — trace path and body rule tests.
- `internal/health/checker.go`, `internal/health/checker_test.go` — keep GET for body-rule profiles.
- `cmd/mosdns-cdnctl/main.go` — `identityPath`, trace profiles, no status expectation.
- `cmd/mosdns-cdnctl/main_test.go` — profile construction tests.
- `internal/optimizer/runner.go` — profile validation still uses the candidate validator (no status requirement).
- `configs/mosdns.yaml` — regenerated render output.
- `README.md` — new, DeepWiki badge.
- `packaging/man/mosdns-router.8`, `packaging/man/mosdns-cdnctl.1` — address and probe documentation.
- `packaging/debian/control` — listener list in the package description.
- `Makefile` / `scripts/build-deb.sh` / `packaging/debian/changelog` — version 0.5.0.

## Review Focus

- A client sends a query to `127.0.0.1:15352` for a name that is **not** on the China list: it must still go to the domestic DHCP resolvers, because the fixed address means "domestic DNS", not "the normal router".
- The domestic listener collides with the main listener, the API listener, or the DNSCrypt listener: rendering must refuse rather than bind two servers to one socket.
- A trace response is a redirect, a 403 challenge page, or a body containing `Error`: all refused; a 500 whose body has no `error` passes, because the user's rule is the body.
- A body is larger than 64 KiB: refused with the read byte count, and the health check still reads the body rather than switching to HEAD.
- The health check must not turn the trace profile into a HEAD and silently accept an empty body.
- No address outside loopback appears in the committed routing document; the `127.0.0.1` scan still passes.

---

### Task 1: Domestic fixed listener

**Files:**
- Modify: `internal/mosdnsconfig/render.go` (constants, `afterForeignBranch`, `resolve`)
- Test: `internal/mosdnsconfig/render_test.go`, `internal/mosdnsconfig/domestic_routing_test.go`
- Regenerate: `configs/mosdns.yaml`

**Interfaces:**
- Produces: `const domesticListenAddress = "127.0.0.1:15352"`; `func DomesticListenAddress() string`; tags `tagUDPDomestic = "udp_server_domestic"`, `tagTCPDomestic = "tcp_server_domestic"`.
- Consumers: docs/man pages, installer docs; no Go caller outside `mosdnsconfig` except tests.

- [ ] **Step 1: Write failing render tests** asserting the committed document carries two servers on `127.0.0.1:15352` whose entry is `cn_path`, that the main servers still point at `127.0.0.1:53`/`main`, and that a `Paths.Listen` or injected foreign listener equal to `127.0.0.1:15352` is refused.
- [ ] **Step 2: Run the tests and confirm they fail on the missing listener.**
- [ ] **Step 3: Add the constant, the two plugin entries in `afterForeignBranch`, and collision checks in `resolve`/`checkListen` so 15352 is reserved.**
- [ ] **Step 4: Regenerate `configs/mosdns.yaml` with `MOSDNS_ROUTER_UPDATE=1 go test ./internal/mosdnsconfig`, confirm only the expected bytes changed, and run the mosdnsconfig suite.**
- [ ] **Step 5: Add a routing test that a query to the domestic entry is answered by the DHCP forwarder and never by the foreign forward.**
- [ ] **Step 6: Commit.**

### Task 2: Trace URL and body rule

**Files:**
- Modify: `internal/candidate/cloudfront.go` (field, validation, canonicalisation)
- Modify: `internal/prober/http.go` (`checkProfileBody`, status check)
- Modify: `internal/health/checker.go` (`healthProfile`)
- Modify: `cmd/mosdns-cdnctl/main.go` (`identityPath`, `identityProfiles`)
- Test: `internal/prober/prober_test.go`, `internal/health/checker_test.go`, `cmd/mosdns-cdnctl/main_test.go`
- Regenerate: nothing.

**Interfaces:**
- Produces: `ProbeProfile.BodyMustNotContain []string` (YAML `body_must_not_contain`); identity profiles carry `URL: "https://<name>/cdn-cgi/trace"`, no `ExpectedStatus`, `BodyMustNotContain: []string{"error"}`.
- Consumes: `checkProfileBody` still returns bytes read; `HTTPMetrics.BodyBytes` unchanged.

- [ ] **Step 1: Write failing prober tests** with a local TLS server: trace body without `error` passes with a profile that names no status; body with `Error` fails; body with lowercase `error` fails; path is `/cdn-cgi/trace`; a 403 with a clean body passes (status is not consulted); oversized body still refused with the cap-plus-one count.
- [ ] **Step 2: Run the tests and confirm they fail.**
- [ ] **Step 3: Implement `BodyMustNotContain` validation (non-empty, bounded, no control characters, case-insensitive de-duplication), teach `checkProfileBody` to read when either a digest or a body rule exists, and make the case-insensitive substring check.**
- [ ] **Step 4: Make `ExpectedStatus` optional in `CloudFrontProfile.Validate`; keep URL/port/method/header/digest checks.**
- [ ] **Step 5: Update `identityPath` and `identityProfiles`; add `cmd/mosdns-cdnctl` tests that every profile URL ends in `/cdn-cgi/trace`, names no status, and carries the `error` rule.**
- [ ] **Step 6: Update `healthProfile` to keep GET for a profile with a body rule, and add a health test that a body-rule profile is not downgraded to HEAD.**
- [ ] **Step 7: Run the prober, health, cdnctl and optimizer suites; fix call sites that assumed a required status.**
- [ ] **Step 8: Commit.**

### Task 3: README and DeepWiki

**Files:**
- Create: `README.md`

- [ ] **Step 1: Write a short README (what the package is, the two branches, the fixed addresses 53/15352/15353/15354, install pointer) with `[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/moseasyer/mosdns-router-ng3)` at the top.**
- [ ] **Step 2: Check the badge URL resolves and the markdown renders.**
- [ ] **Step 3: Commit.**

### Task 4: Documentation, version, merge, build, release

**Files:**
- Modify: `packaging/man/mosdns-router.8`, `packaging/man/mosdns-cdnctl.1`, `packaging/debian/control`, `packaging/debian/changelog`, `Makefile`, `scripts/build-deb.sh` (version literals).
- Modify: any test asserting the package version.

- [ ] **Step 1: Document 15352 as the domestic fixed address and the trace probe acceptance rule in both man pages and the package description.**
- [ ] **Step 2: Bump `PACKAGE_VERSION` to `0.5.0` everywhere it is asserted; update the changelog.**
- [ ] **Step 3: Run `gofmt -l`, `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `installer/tests`, `bridge/tests`, and `scripts/assert-deb.sh` on a local package.**
- [ ] **Step 4: Merge the branch into `master` with `--no-ff`, push `master` to `ng3`.**
- [ ] **Step 5: Dispatch `build-deb.yml`, wait for success, record the run id and artifact sha256.**
- [ ] **Step 6: Dispatch `publish-release.yml` with that run id and tag `v0.5.0`, wait for success, download the release asset, and compare sha256 with the Actions artifact.**
- [ ] **Step 7: Record the result in the final report.**
