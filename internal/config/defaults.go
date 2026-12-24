package config

// The ECH defaults below are the measured ones, and the derivation is written down
// because the constant they replace had none, which is the only reason it was wrong.
const (
	// echStaleGraceSeconds is how long a key past its own lifetime still serves, and
	// it is TWO refresh intervals: one failed fetch, and the retry after it. The
	// plugin refreshes every five minutes (echRotationInterval in
	// plugin/executable/cdn_rewrite/ech_provider.go), so ten minutes covers the one
	// fetch that fails and the one that replaces it.
	//
	// It was 900 seconds, and nothing in the repository said why. Measured against
	// the two references: Total-ECH's README says Cloudflare ROTATES HOURLY with the
	// config valid for more than three hours, and cloudflare-ech.com's HTTPS TTL
	// measured 295-300s. So fifteen minutes was twelve times tighter than the
	// validity window it sat inside, and a fifteen-minute source outage killed every
	// force-ECH domain at once while the key it was refusing was still good for two
	// hours and forty minutes more.
	//
	// The rotation makes this grace nearly unnecessary, and that is the better
	// argument for it: with interchangeable sources and a five-minute cadence, one
	// failed fetch is survived by the next tick asking a DIFFERENT source, and
	// refreshTick asks successive sources inside that tick rather than waiting for
	// the next one. The grace only has to cover that retry, not the upstream's whole
	// validity window -- which is why it is two intervals and not a number anyone
	// has to look up.
	echStaleGraceSeconds = 600
)

// echDefaultSources are the four domains the ECH key is fetched from.
//
// **All four were MEASURED on 2026-12-11 to publish a byte-identical
// ECHConfigList** -- sha256 4b32e1af971171fc..., config_id 0x47, public_name
// cloudflare-ech.com for every one of them -- and that is what makes rotating
// between them safe: the key does not change, so which domain answered is not a fact
// a client can observe.
//
// **The five encryptedsni.com names that used to be here were removed on
// 2026-12-11, because they were NOT interchangeable with these four.** They publish
// under the same public_name cloudflare-ech.com and a different ECHConfigList:
// config_id 0xf0, different HPKE public-key bytes, sha256 71a22bc3ef3c5375.... A
// public name is not the key -- a client encrypts to the bytes in the list -- so
// serving whichever group the rotation happened to reach sends clients to a key the
// other group does not publish. ech_provider.fetch now refuses a replacement whose
// ECHConfigList bytes differ from the held key while that key is inside its grace,
// so a list mixing the two groups would spend most of the rotation refused rather
// than refreshing the key. No other measured name agreed with these four.
//
// **The list is spread over FOUR DISTINCT DNS ZONES, and the spread is the point
// rather than a decoration.** ECH is enabled per zone, not per platform: a zone
// dropping it is one edit, and a list made of four hostnames inside one zone would
// lose all four at the same instant. So the four zones here are cloudflare-ech.com,
// crypto.cloudflare.com, discordapp.com and cdn.discordapp.com.
//
// **A source that stops publishing an ech parameter costs nothing, and the reason
// is in ech_provider.refreshTick.** A tick asks successive sources until one of
// them ANSWERS rather than asking one and waiting for the next tick, because the
// rotation position advances once per attempt and the grace is ten minutes: a
// refresher that asked exactly one source per tick would walk four sources in
// twenty minutes and the key would die before the rotation reached a source that
// answers. That is what makes a list longer than the grace survivable, and it is
// also why the number of sources does not change how often a source is asked.
//
// Two domains measured to publish an ECHConfigList are NOT here and must not be
// added. `defo.ie` publishes one whose public_name is cover.defo.ie, which is not
// interchangeable: it would become the inner SNI of every ClientHello this router
// rewrites, and no other site's edge accepts it. `cf.ech`, which Total-ECH
// recommends, does not resolve.
//
// **And a domain measured NOT to publish one must not be added either**, which is
// most of Cloudflare: cloudflare.com, www, developers, cdnjs, blog, dash, support,
// cloudflare-dns and cdn.cloudflare.com all return a NOERROR HTTPS record with no
// ech parameter. About ninety hostnames were probed on 2026-10-03 and every one
// that answered with an ech parameter is either one of the four above or one of the
// encryptedsni.com names excluded above.
var echDefaultSources = []string{
	// zone 1 of 4
	"cloudflare-ech.com",
	// zone 2 of 4
	"crypto.cloudflare.com",
	// zone 3 of 4
	"discordapp.com",
	// zone 4 of 4
	"cdn.discordapp.com",
}

func Defaults() Policy {
	return Policy{
		SchemaVersion: 1,
		Schedule:      "03:30",
		// automatic is false in both, and written out rather than left to the zero
		// value so a reader of Defaults() can see the decision rather than infer it.
		// The China entry switches are the other way round and are on, so they are
		// written out too: absent would mean the same thing to a decoder, but a file
		// an operator reads has to be able to say which entries are in the list.
		Lists: ListsPolicy{
			China:      ChinaListPolicy{Automatic: false, Google: enabledByDefault(), Apple: enabledByDefault()},
			Cloudflare: CloudflareListPolicy{Automatic: false},
		},
		Foreign: ForeignPolicy{
			DefaultProvider: "Quad9 Secure DNSCrypt v2",
			ECS:             false,
			// 2, not mosdns's own 1, and the reason is in the spec: at 1 the
			// selection is `rand.IntN` plus a modular walk
			// (pkg/executable/forward/forward.go:265-267), which is load balancing
			// and not redundancy. This package's own dhcp_forward already uses 2.
			// The cost is one extra outbound attempt per query and a warn line per
			// failure -- NOT latency, because each attempt carries its own timeout
			// (forward.go:272) and the loop returns on the first non-error answer
			// (forward.go:302-319).
			Concurrent: 2,
			// Two transports out, not two addresses for one process: the packaged
			// DNSCrypt resolver, and a DoQ endpoint mosdns dials itself. Quad9 is the
			// same provider and the same trust root on both roads.
			Upstreams: defaultForeignUpstreams(),
		},
		ForeignCache: ForeignCache{
			// The value the renderer already wrote as a constant
			// (internal/mosdnsconfig/render.go), which was explicitly NOT a
			// measurement. Moving it here does not make it one.
			Size: 1024,
			// 0 means no clamp, and the ttl plugin is then not rendered at all --
			// because ApplyMaximumTTL(m, 0) sets every record to TTL 0
			// (pkg/dnsutils/msg.go:65-67 -> :94-112, the clamp at :101-104). 0 is
			// also what keeps the committed routing document byte-identical.
			TTLMax: 0,
			TTLMin: 0,
		},
		CDN: CDNPolicy{
			IPVersion:                requiredIPVersion,
			SuppressAAAA:             true,
			Cloudflare:               CloudflarePolicy{MaxCandidates: 512, ForceECH: enabledByDefault()},
			LatencyCandidateCount:    10,
			Combined:                 CombinedPolicy{LatencyTop: 3, BandwidthTop: 3},
			SwitchImprovementPercent: 10,
			Health: HealthPolicy{
				IntervalSeconds:  120,
				FailureThreshold: 3,
			},
			Bandwidth: BandwidthPolicy{
				DailyBytes:          maximumDailyBudgetBytes,
				PerCandidateBytes:   maximumPerCandidateBytes,
				PerCandidateSeconds: maximumPerCandidateSeconds,
			},
		},
		ECH: ECHPolicy{
			Enabled:           true,
			FailurePolicy:     "strict",
			StaleGraceSeconds: echStaleGraceSeconds,
			Sources:           append([]string(nil), echDefaultSources...),
		},
		DHCP: DHCPPolicy{
			FailurePolicy: "disable-current",
		},
		Cache: CachePolicy{
			PersistentDump: false,
		},
	}
}

// enabledByDefault is the *bool a switch carries when this project ships it on. A
// pointer rather than a value because the field's meaning is three-state -- on,
// off, and absent -- and a bool cannot spell the third, which is the state every
// policy written before the field existed decodes to.
func enabledByDefault() *bool {
	on := true
	return &on
}

// defaultForeignUpstreams is the shipped foreign route.
//
// The DoQ entry's bootstrap is one of the same plain-DNS Quad9 addresses the
// DNSCrypt renderer already uses, for the same reason: this machine's only resolver
// is the router, so a domain upstream has to name somewhere else to resolve its own
// name. A bootstrap is not a query path -- foreign queries never go there -- and the
// address is outside every set this package refuses.
func defaultForeignUpstreams() []ForeignUpstream {
	return []ForeignUpstream{
		{Kind: UpstreamKindDNSCrypt, Name: "quad9-dnscrypt"},
		{
			Kind: UpstreamKindUpstream,
			Name: "quad9-doq",
			Addr: "quic://dns.quad9.net:853",
			// ONE bootstrap, not two. mosdns reads exactly one per upstream
			// (pkg/upstream/utils.go:77-90 parses the whole string as one
			// address), so a second resolver here would render into a document the
			// router refuses to load. The plan assumed a comma-joined list and that
			// does not parse.
			Bootstrap: []string{"9.9.9.9:53"},
		},
	}
}
