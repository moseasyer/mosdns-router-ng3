# Domestic Fixed Address, `/cdn-cgi/trace` Identity Probe, and Force-ECH Pattern Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Give the domestic branch a fixed loopback address (`127.0.0.1:15352`), make the Cloudflare identity proof ask each candidate for `https://<hostname>/cdn-cgi/trace` and accept it unless the body contains `error` (case-insensitive substring, grep semantics), add a wildcard form to `force-ech-domains.txt` that matches every subdomain of a base domain, add the DeepWiki auto-refresh badge, then document, version, merge, build and release the result.

**Architecture:** The domestic listener is two more rendered `udp_server`/`tcp_server` entries whose `entry` is `cn_path`; the address is one exported constant. The identity proof adds `ProbeProfile.BodyMustNotContain`, checked by the existing bounded body reader; `ExpectedStatus` becomes optional so the trace profile is held to the body rule rather than to a status the operator did not ask for. `identityPath` changes from `/` to `/cdn-cgi/trace`, and the health check keeps GET for a profile that names a body rule because a HEAD has no body to inspect. `force-ech-domains.txt` gains `*.example.com` and `.example.com` as subdomain patterns while a bare `example.com` stays an exact match; one matcher in `internal/statewatch` is shared by the rewriter and the CLI, and patterns are not identity profiles because there is no single hostname to prove.

**Tech Stack:** Go 1.25, MOSDNS v5.3.4, `internal/mosdnsconfig`, `internal/prober`, `internal/candidate`, `internal/health`, `internal/statewatch`, `plugin/executable/cdn_rewrite`, Python installer tests, systemd package, GitHub Actions.

**Spec:** The user's messages of 2026-10-28 and 2026-12-07 (this session), items 1-5. There is no separate spec document; this plan records the decisions and the exact acceptance criteria.

## Global Constraints

- Do not use Aliyun mirrors for any download (user instruction, still in force).
- The domestic address is exactly `127.0.0.1:15352`, on UDP and TCP.
- The trace URL is exactly `https://<hostname>/cdn-cgi/trace`; the only response-body rule is "does not contain `error`", matched case-insensitively as a substring (grep semantics, so `terror` and `Error` both fail).
- The TLS certificate is still verified for the profile hostname; the connection still goes to the candidate address, never to a resolved name.
- A profile that names no `expected_status` does not check the status; a profile that names statuses still checks them.
- `example.com` is an exact match. `*.example.com` and `.example.com` match subdomains only (`a.example.com`, `a.b.example.com`) and never the apex. Validation refuses `*.com`, `*.example.com.`, `*.*.example.com`, `*.1.2.3.4` and `*example.com`.
- A wildcard entry is not an identity profile: the CLI proves the representative domain plus every exact entry, because a pattern has no single hostname for a certificate to name.
- `configs/mosdns.yaml` and `configs/policy.yaml` are generated files; regenerate, never hand-edit.
- Version bump: `0.4.0` -> `0.5.0` (new behaviour, no breaking state change).
- Release must be the exact `build-deb` artifact promoted by `publish-release`; verify sha256 equality between the Actions artifact and the downloaded release asset.
- Keep `gofmt`, `go vet`, `go build ./...`, `go test ./...`, installer tests and bridge tests green.

## File Structure

- `internal/mosdnsconfig/render.go` — domestic listener constant, tags, rendering, collision checks.
- `internal/mosdnsconfig/render_test.go`, `internal/mosdnsconfig/domestic_routing_test.go` — render and routing assertions.
- `internal/candidate/cloudfront.go` — `ProbeProfile.BodyMustNotContain`, validation, helpers.
- `internal/prober/http.go` — body rule reader, optional status.
- `internal/prober/prober_test.go` — trace path and body rule tests.
- `internal/health/checker.go`, `internal/health/checker_test.go` — keep GET for body-rule profiles.
- `internal/statewatch/text.go`, `internal/statewatch/watcher_test.go` — wildcard parsing, validation and matching.
- `plugin/executable/cdn_rewrite/cdn_rewrite.go`, `cdn_rewrite_test.go` — forced-ECH matching through the shared matcher.
- `cmd/mosdns-cdnctl/main.go`, `main_test.go` — `identityPath`, trace profiles, no status expectation, wildcard entries skipped from identity profiles.
- `configs/mosdns.yaml` — regenerated render output.
- `README.md` — new, DeepWiki auto-refresh badge.
- `packaging/config/force-ech-domains.txt` — wildcard syntax documentation.
- `packaging/man/mosdns-router.8`, `packaging/man/mosdns-cdnctl.1` — address, trace probe and wildcard documentation.
- `packaging/debian/control`, `packaging/debian/changelog`, `scripts/build-deb.sh` — version 0.5.0.
- `.github/workflows/build-deb.yml`, `.github/workflows/publish-release.yml` — dispatched, not edited.

## Review Focus

- A client sends a query to `127.0.0.1:15352` for a name that is **not** on the China list: it must still go to the domestic DHCP resolvers, because the fixed address means "domestic DNS", not "the normal router".
- The domestic listener collides with the main listener, the API listener, or the DNSCrypt listener: rendering must refuse rather than bind two servers to one socket.
- A trace response is a redirect, a 403 challenge page, or a body containing `Error`: all refused; a 500 whose body has no `error` passes, because the user's rule is the body.
- A body is larger than 64 KiB: refused with the read byte count, and the health check still reads the body rather than switching to HEAD.
- The health check must not turn the trace profile into a HEAD and silently accept an empty body.
- `*.example.com` must not match `example.com`, `notexample.com` or `evil-example.com`; matching is case-insensitive and tolerates the query's trailing dot.
- A wildcard entry must not become an identity profile whose hostname is `*.example.com`.
- No address outside loopback appears in the committed routing document; the `127.0.0.1` scan still passes.
- The release asset's sha256 is the artifact's sha256, not a fresh build of the same commit.

---

### Task 1: Domestic fixed listener (complete)

**Status:** Complete in commit `5901c53` ("Domestic fixed listener at 127.0.0.1:15352"). The rendered document carries `domestic_udp_server` and `domestic_tcp_server` on `127.0.0.1:15352`, both entering `cn_path`, and the routing test proves a query to that entry is answered by the DHCP forwarder and never by the foreign forward.

**Files:**
- Modify: `internal/mosdnsconfig/render.go` (constants, `afterForeignBranch`, `resolve`)
- Test: `internal/mosdnsconfig/render_test.go`, `internal/mosdnsconfig/domestic_routing_test.go`
- Regenerate: `configs/mosdns.yaml`

- [x] **Step 1: Write failing render tests** asserting the committed document carries two servers on `127.0.0.1:15352` whose entry is `cn_path`, that the main servers still point at `127.0.0.1:53`/`main`, and that a `Paths.Listen` or injected foreign listener equal to `127.0.0.1:15352` is refused.
- [x] **Step 2: Run the tests and confirm they fail on the missing listener.**
- [x] **Step 3: Add the constant, the two plugin entries in `afterForeignBranch`, and collision checks in `resolve`/`checkListen` so 15352 is reserved.**
- [x] **Step 4: Regenerate `configs/mosdns.yaml` with `MOSDNS_ROUTER_UPDATE=1 go test ./internal/mosdnsconfig`, confirm only the expected bytes changed, and run the mosdnsconfig suite.**
- [x] **Step 5: Add a routing test that a query to the domestic entry is answered by the DHCP forwarder and never by the foreign forward.**
- [x] **Step 6: Commit.**

### Task 2: Trace URL and body rule

**Files:**
- Modify: `internal/candidate/cloudfront.go` (field, validation, canonicalisation)
- Modify: `internal/prober/http.go` (`checkProfileBody`, status check)
- Modify: `internal/health/checker.go` (`healthProfile`)
- Modify: `cmd/mosdns-cdnctl/main.go` (`identityPath`, `identityProfiles`)
- Test: `internal/candidate/cloudfront_test.go`, `internal/prober/prober_test.go`, `internal/health/checker_test.go`, `cmd/mosdns-cdnctl/main_test.go`

**Interfaces:**
- Produces: `ProbeProfile.BodyMustNotContain []string` (YAML `body_must_not_contain`); identity profiles carry `URL: "https://<name>/cdn-cgi/trace"`, no `ExpectedStatus`, `BodyMustNotContain: []string{"error"}`.
- Consumes: `checkProfileBody` still returns bytes read; `HTTPMetrics.BodyBytes` unchanged.

- [ ] **Step 1: Write failing candidate tests** that a profile with a trace URL and no `expected_status` parses, that `body_must_not_contain` round-trips, and that an empty, oversized, control-character or case-duplicate rule is refused.

```go
func TestParseCloudFrontProfilesAcceptsATraceProfileWithNoExpectedStatus(t *testing.T) {
	document := profileFile(profileBody(
		"hostname: "+fixtureHostname,
		"url: https://"+fixtureHostname+"/cdn-cgi/trace",
		"body_must_not_contain: [error]"))
	profiles, err := ParseCloudFrontProfiles(strings.NewReader(document))
	if err != nil {
		t.Fatalf("ParseCloudFrontProfiles: %v", err)
	}
	if len(profiles[0].Profile.ExpectedStatus) != 0 {
		t.Errorf("expected_status = %v, want none", profiles[0].Profile.ExpectedStatus)
	}
	if !slices.Equal(profiles[0].Profile.BodyMustNotContain, []string{"error"}) {
		t.Errorf("body rules = %v, want [error]", profiles[0].Profile.BodyMustNotContain)
	}
}
```

- [ ] **Step 2: Run the candidate tests and confirm they fail on the unknown field and the required status.**

Run: `go test ./internal/candidate -run 'TraceProfile|BodyMustNotContain' -count=1`
Expected: FAIL, `field body_must_not_contain not found` and/or `expected_status must name at least one status`.

- [ ] **Step 3: Add `BodyMustNotContain` and its validation, and make `ExpectedStatus` optional.** Validation: every rule non-empty, at most 256 bytes, no control characters, no case-insensitive duplicates. Keep status range/repeat checks when statuses are present.

```go
// maximumBodyRefusalLength bounds one literal the body must not contain. A rule
// is a short marker such as "error", not a document.
const maximumBodyRefusalLength = 256

func (p CloudFrontProfile) Validate() error {
	// ... existing hostname, URL, port and method checks ...
	seen := make(map[int]struct{}, len(p.Profile.ExpectedStatus))
	for index, status := range p.Profile.ExpectedStatus {
		// ... existing range and repeat checks ...
	}
	rules, err := canonicalBodyRefusals(p.Profile.BodyMustNotContain)
	if err != nil {
		return err
	}
	p.Profile.BodyMustNotContain = rules
	// ... existing header and digest checks ...
}
```

- [ ] **Step 4: Run the candidate tests; confirm they pass.**

- [ ] **Step 5: Write failing prober tests** with a local TLS server: a trace body without `error` passes with a profile that names no status; a body with `Error`, `ERROR` or `error` fails; a body containing `terror` fails because the rule is a substring; the path is the profile's `/cdn-cgi/trace`; a 403 with a clean body passes (status is not consulted); a 500 with a clean body passes; an oversized body is still refused with the cap-plus-one count.

```go
func TestHTTPSAcceptsACleanTraceBodyWhenTheProfileNamesNoStatus(t *testing.T) {
	authority := newTestAuthority(t)
	server, requests := mustIdentityServer(t, authority, profileHostname, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("fl=1f\nh=example.test\n"))
	})
	measure, _ := mustProberFor(t, authority, server)
	profile := identityProfile(t, server, profileHostname, nil)
	profile.URL = "https://" + profileHostname + "/cdn-cgi/trace"
	profile.BodySHA256 = ""
	profile.BodyMustNotContain = []string{"error"}

	if _, err := measure.HTTPS(t.Context(), identityCandidate(profileHostname), profile); err != nil {
		t.Fatalf("a clean trace body with no status claim was refused: %v", err)
	}
	if got := requests.last(t).path; got != "/cdn-cgi/trace" {
		t.Errorf("path = %q, want /cdn-cgi/trace", got)
	}
}
```

- [ ] **Step 6: Run the prober tests and confirm they fail** because the body is not read when there is no digest and the status is still required.

- [ ] **Step 7: Implement the body rule.** Read the bounded body when either `BodySHA256` or `BodyMustNotContain` is non-empty; keep the digest check; for each rule, fail when `bytes.Contains(bytes.ToLower(body), []byte(strings.ToLower(rule)))`. Skip the status check when `ExpectedStatus` is empty.

- [ ] **Step 8: Run the prober tests; confirm they pass, including the oversized-body case.**

- [ ] **Step 9: Update `healthProfile`** to keep GET when `BodySHA256 != "" || len(BodyMustNotContain) > 0`, and add a health test that a body-rule profile is not downgraded to HEAD.

- [ ] **Step 10: Update `identityPath` to `/cdn-cgi/trace` and `identityProfiles`** to build a profile with no `ExpectedStatus` and `BodyMustNotContain: []string{"error"}`. Add a cdnctl test that the representative profile and every exact identity profile end in `/cdn-cgi/trace`, name no status, and carry the `error` rule.

- [ ] **Step 11: Run the prober, health, cdnctl, candidate and optimizer suites; fix call sites that assumed a required status.**

Run: `go test ./internal/prober ./internal/health ./internal/candidate ./internal/optimizer ./cmd/mosdns-cdnctl -count=1`
Expected: PASS.

- [ ] **Step 12: Commit.**

### Task 3: Wildcard force-ECH matching

**Files:**
- Modify: `internal/statewatch/text.go` (validation, `MatchesDomain`, `IsWildcard`)
- Test: `internal/statewatch/watcher_test.go`
- Modify: `plugin/executable/cdn_rewrite/cdn_rewrite.go` (`forcesECH`)
- Test: `plugin/executable/cdn_rewrite/cdn_rewrite_test.go`
- Modify: `cmd/mosdns-cdnctl/main.go` (`identityProfiles`)
- Test: `cmd/mosdns-cdnctl/main_test.go`
- Modify: `packaging/config/force-ech-domains.txt`

**Interfaces:**
- Produces: `func MatchesDomain(entries []string, name string) bool` and `func IsWildcard(entry string) bool`.
- Consumes: `TextWatcher.Snapshot() []string`; `identityProfiles([]string)`.

- [ ] **Step 1: Replace the wildcard refusal case with failing acceptance and matching tests.**

```go
func TestTextWatcherAcceptsWildcardsAndMatchesOnlySubdomains(t *testing.T) {
	path := statePath(t, "force-ech-domains.txt")
	replaceFile(t, path, []byte("exact.example.net\n*.example.com\n.example.org\n"))
	watcher := watchText(t, path, nil, Options{PollInterval: fastPoll})
	if err := watcher.ReloadNow(); err != nil {
		t.Fatalf("a wildcard list was refused: %v", err)
	}
	if !MatchesDomain(watcher.Snapshot(), "a.example.com.") {
		t.Error("a subdomain was not matched by *.example.com")
	}
	if !MatchesDomain(watcher.Snapshot(), "a.b.example.com") {
		t.Error("a deeper subdomain was not matched by *.example.com")
	}
	if MatchesDomain(watcher.Snapshot(), "example.com") {
		t.Error("*.example.com matched its apex")
	}
	if MatchesDomain(watcher.Snapshot(), "notexample.com") {
		t.Error("*.example.com matched a name that only ends in example.com")
	}
	if MatchesDomain(watcher.Snapshot(), "evil-example.com") {
		t.Error("*.example.com matched a sibling name")
	}
	if !MatchesDomain(watcher.Snapshot(), "a.example.org") {
		t.Error(".example.org did not match a subdomain")
	}
	if MatchesDomain(watcher.Snapshot(), "example.org") {
		t.Error(".example.org matched its apex")
	}
	if !MatchesDomain(watcher.Snapshot(), "EXACT.EXAMPLE.NET") {
		t.Error("an exact entry stopped matching case-insensitively")
	}
	if MatchesDomain(watcher.Snapshot(), "sub.exact.example.net") {
		t.Error("an exact entry matched a subdomain")
	}
}
```

- [ ] **Step 2: Add the refusal matrix entries** `*`, `*.com`, `*.example.com.`, `*.*.example.com`, `*.1.2.3.4`, `*example.com`, `.` and `.com`; each must be a `LineError` and the last valid list must survive.

- [ ] **Step 3: Run the statewatch tests and confirm they fail** because wildcards are still refused.

- [ ] **Step 4: Implement wildcard validation and matching.**

```go
// wildcardBase returns the base domain of a subdomain pattern. Both spellings
// are accepted and mean the same thing: *.example.com and .example.com match
// every name below example.com and never example.com itself.
func wildcardBase(entry string) (string, bool) {
	switch {
	case strings.HasPrefix(entry, "*."):
		return entry[2:], true
	case strings.HasPrefix(entry, "."):
		return entry[1:], true
	default:
		return "", false
	}
}

func IsWildcard(entry string) bool {
	_, wildcard := wildcardBase(entry)
	return wildcard
}

func MatchesDomain(entries []string, name string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	for _, entry := range entries {
		entry = strings.ToLower(entry)
		if entry == name {
			return true
		}
		if base, wildcard := wildcardBase(entry); wildcard && strings.HasSuffix(name, "."+base) {
			return true
		}
	}
	return false
}
```

`domainRefusal` strips the marker first, then applies the existing DNS-name and label rules to the base, including the two-label minimum and the IP-literal refusal.

- [ ] **Step 5: Run the statewatch tests; confirm they pass.**

- [ ] **Step 6: Write a failing rewriter test** that `*.example.com` forces ECH for `a.example.com` and `a.b.example.com`, not for `example.com` or `notexample.com`.

```go
func TestAForceECHWildcardForcesItsSubdomains(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.forcePath, []byte("*.example.com\n"))
	h.waitFor(t, "the wildcard allowlist to be served", func() bool {
		return len(h.plugin.force.Snapshot()) == 1 && h.plugin.force.Snapshot()[0] == "*.example.com"
	})
	if !forcedIsServed(t, h, "a.example.com.") {
		t.Error("a subdomain of the wildcard is not forced")
	}
	if !forcedIsServed(t, h, "a.b.example.com.") {
		t.Error("a deeper subdomain of the wildcard is not forced")
	}
	if forcedIsServed(t, h, "example.com.") {
		t.Error("the wildcard forced its apex")
	}
	if forcedIsServed(t, h, "notexample.com.") {
		t.Error("the wildcard forced a name outside its base")
	}
}
```

- [ ] **Step 7: Replace the loop in `forcesECH` with `statewatch.MatchesDomain(p.force.Snapshot(), bare)`** and run the rewriter tests.

- [ ] **Step 8: Write a failing cdnctl test** that a wildcard entry is not turned into an identity profile while exact entries still are.

```go
func TestIdentityProfilesSkipWildcardPatterns(t *testing.T) {
	profiles, err := identityProfiles([]string{"speed.cloudflare.com", "*.example.com", "exact.example.com"})
	if err != nil {
		t.Fatalf("identityProfiles: %v", err)
	}
	if len(profiles) != 2 {
		t.Fatalf("profiles = %d, want the representative and the exact entry", len(profiles))
	}
	for _, profile := range profiles {
		if strings.Contains(profile.Hostname, "*") {
			t.Errorf("wildcard %q became an identity profile", profile.Hostname)
		}
	}
}
```

- [ ] **Step 9: Skip `statewatch.IsWildcard(domain)` in `identityProfiles`** with a comment that a pattern has no single hostname to prove, and run the cdnctl suite.

- [ ] **Step 10: Update `packaging/config/force-ech-domains.txt`** to document the three forms and the identity-proof consequence.

- [ ] **Step 11: Run the statewatch, rewriter, cdnctl and candidate suites; commit.**

Run: `go test ./internal/statewatch ./plugin/executable/cdn_rewrite ./cmd/mosdns-cdnctl ./internal/candidate -count=1`
Expected: PASS.

### Task 4: README and DeepWiki auto-refresh badge

**Files:**
- Create: `README.md`

- [ ] **Step 1: Write a short README** (what the package is, the two branches, the fixed addresses 53/15352/15353/15354, install pointer) with the DeepWiki badge at the top. The badge is the auto-refresh marker: DeepWiki re-indexes repositories that display it.

```markdown
# mosdns-router

[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/moseasyer/mosdns-router-ng3)

A loopback-only DNS router with a domestic/foreign split, a DNSCrypt foreign
resolver, and a CDN address selector. ...
```

- [ ] **Step 2: Verify the badge URL resolves and the markdown renders.**

Run: `curl -fsSI https://deepwiki.com/badge.svg | sed -n '1,5p'`
Expected: HTTP 200 and an image content type.

- [ ] **Step 3: Commit.**

### Task 5: Documentation, version, merge, build, release

**Files:**
- Modify: `packaging/man/mosdns-router.8`, `packaging/man/mosdns-cdnctl.1`, `packaging/debian/control`, `packaging/debian/changelog`, `scripts/build-deb.sh`.

- [ ] **Step 1: Document 15352 as the domestic fixed address and the trace probe acceptance rule in both man pages and the package description.** Also document the force-ECH wildcard forms and the fact that a wildcard is not an identity profile.
- [ ] **Step 2: Bump `PACKAGE_VERSION` to `0.5.0`; set the control file's `Version:` to `0.5.0` and add a 0.5.0 changelog entry covering the domestic listener, the trace probe, and wildcard matching.**
- [ ] **Step 3: Run `gofmt -l`, `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `installer/tests`, `bridge/tests`, and `scripts/assert-deb.sh` on a local package.**
- [ ] **Step 4: Merge the branch into `master` with `--no-ff`, push `master` to `ng3`, and confirm local `master` and `ng3/master` name the same commit.**
- [ ] **Step 5: Dispatch `build-deb.yml` on `master`, wait for success, record the run id and artifact sha256.**
- [ ] **Step 6: Dispatch `publish-release.yml` with that run id and tag `v0.5.0`, wait for success, download the release asset, and compare sha256 with the Actions artifact.**
- [ ] **Step 7: Record the result in the final report.**
