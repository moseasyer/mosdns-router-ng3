package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/IrineSistiana/mosdns/v5/pkg/upstream"

	"mosdns-router/internal/candidate"
	"mosdns-router/internal/config"
	"mosdns-router/internal/filelock"
	"mosdns-router/internal/mosdnsconfig"
	"mosdns-router/internal/optimizer"
	"mosdns-router/internal/prober"
	"mosdns-router/internal/rules"
)

// The paths the packaged service installs its list into. They are the defaults
// so the daily check timer and an operator's pin both act on the list the router
// reads, and they are overridable so a test or a second installation can use its
// own directory.
const (
	defaultSourceLockPath  = "/var/lib/mosdns/lists/source-lock.json"
	defaultListFilePath    = "/var/lib/mosdns/lists/cn-domains.txt"
	defaultControlLockPath = "/var/lib/mosdns/runtime/control.lock"
)

// pinRef is the only ref `--pin-remote` accepts. The reviewed commit comes from
// the repository's default branch, so there is no ref for an operator to name.
const pinRef = "HEAD"

// updateListTimeout bounds one update, so a timer run or a pin cannot hang on a
// slow or unresponsive origin.
const updateListTimeout = 60 * time.Second

// services is the boundary the commands in this binary use for everything outside
// themselves: the HTTP client that reaches the source, the control lock that keeps
// a publication from colliding with the rest of the control operations, where the
// generated documents live, and the file operations a document publication is
// built from. Everything else, conversion, rendering and publication included, is
// the real implementation.
//
// The three fields the CDN commands need are here for the same reason. The prober
// is the only thing that opens a socket, the candidate source is the only thing
// that reaches the network for addresses, and the clock is what dates a report and
// measures the age of one an apply is reading - so a test that wants any of the
// three to be something else has to be able to say so here.
type services struct {
	newHTTPClient func() *http.Client
	acquireLock   func(path string) (release func() error, err error)
	// documents is where the generated documents are published and which policy
	// they are rendered from, so no test has to write to /etc.
	documents documentPaths
	// documentOps are the file operations a document publication is built from.
	// They are a field so a test can make one of them fail and observe what the
	// operator is left with; production uses the real ones.
	documentOps documentFileOps
	// newProber builds the prober a measurement run measures with.
	newProber func() optimizer.Prober
	// newProberWithECH builds the production prober with the policy's ECH mode.
	// Tests may leave it nil and use newProber as their controlled boundary.
	newProberWithECH func(forceECH bool) optimizer.Prober
	// readCandidates reads the official range document and the user's own list, and
	// is the only thing that puts an address a run will measure into existence. It
	// takes the caller's context because it is the one part of a measurement that
	// fetches over the network, and a fetch that ignored the context would make the
	// collection phase of `test` uncancellable.
	readCandidates func(context.Context, candidateSource) (candidate.CandidateSet, error)
	// reloadSystemd makes systemd re-read its units. The render verb runs it after
	// it writes the generated timer, so a schedule the operator changed takes effect
	// in the same operation that changed it. It is a field so a test can say what a
	// refused reload leaves behind instead of needing a systemd.
	reloadSystemd func() error
	// now is the clock. Every timestamp a report and a selector carry comes from
	// it, so all of them are one reading in production.
	now func() time.Time
	// effectiveUID is who this process is, and emergency-rollback refuses to run
	// as anyone else. It is a field rather than a call to os.Geteuid() inside the
	// command so that a test can say "this is not root" without a container, and
	// so that the refusal is a branch rather than an assumption.
	effectiveUID func() int
	// runInstaller is the whole process boundary of the emergency-rollback verb:
	// it takes the argument array and runs it, or reports why it could not. It is
	// an argv and never a string, so there is no shell between this program and
	// the installer, and it is a field so a test can see the exact array instead
	// of running the installer on whatever machine the test runs on.
	runInstaller func(argv []string) error
	// loadPolicy reads the policy the route is configured in. It is a field so the
	// connectivity check can be handed a policy that is not the installed one,
	// which is the only way to ask "would an operator who added an entry see it?"
	// without writing to /etc on the machine the test runs on.
	loadPolicy func(path string) (config.Policy, error)
	// newUpstream builds a dialable upstream. It is a field so the connectivity
	// check can be handed an upstream that answers, refuses, or never answers,
	// without a network and without a DNS server.
	newUpstream func(addr string, opt upstream.Opt) (upstream.Upstream, error)
	// flushBaseURL is the router's own API address. It is a field so the flush can
	// be pointed at an httptest server; production derives it from the routing
	// document's api block, which is what makes the two unable to disagree.
	flushBaseURL string
}

// productionServicesWith is productionServices with the two boundaries the
// emergency-rollback verb uses replaced. It exists so the rollback's own test can
// name a UID and a fake runner while every other boundary stays the real one, and
// so there is exactly one production definition of both.
func productionServicesWith(effectiveUID func() int, runInstaller func(argv []string) error) services {
	value := productionServices()
	value.effectiveUID = effectiveUID
	value.runInstaller = runInstaller
	return value
}

// productionServices is what the executable runs with: a plain client that
// resolves names through the system resolver, the shared control lock, the
// installed document layout, the real file operations, the real prober, the real
// published range source and the real clock.
func productionServices() services {
	return services{
		newHTTPClient: func() *http.Client { return &http.Client{Timeout: updateListTimeout} },
		acquireLock: func(path string) (func() error, error) {
			lock, err := filelock.Acquire(path)
			if err != nil {
				return nil, err
			}
			return lock.Close, nil
		},
		documents:     productionDocumentPaths(),
		documentOps:   defaultDocumentOps(),
		reloadSystemd: reloadSystemd,
		newProber: func() optimizer.Prober {
			return productionNetworkProber(true)
		},
		newProberWithECH: productionNetworkProber,
		readCandidates: readOfficialAndUserCandidates,
		now:            time.Now,
		effectiveUID:   os.Geteuid,
		runInstaller:   runInstallerScript,
		loadPolicy:     config.Load,
		newUpstream: func(addr string, opt upstream.Opt) (upstream.Upstream, error) {
			return upstream.NewUpstream(addr, opt)
		},
		flushBaseURL: "http://" + mosdnsconfig.APIListenAddress(),
	}
}

// productionNetworkProber applies the operator's Cloudflare ECH switch while
// keeping the same resolver and all certificate-verification behavior.
func productionNetworkProber(forceECH bool) optimizer.Prober {
	return networkProber{inner: prober.New(prober.Options{
		ECHConfig: prober.NewDNSHTTPSResolver("127.0.0.1:53"),
		ForceECH:  &forceECH,
	})}
}

// runInstallerScript is the one place in this program that starts another
// program, and it is here rather than inside the command so that the command's
// only job is deciding whether to call it.
//
// Three properties, all of them the reason this is a five-line function rather
// than an exec.Command call at the point of use:
//
//   - the argument array is passed through as an array, so nothing a caller or a
//     machine can put in a connection UUID or a device name is ever interpreted;
//   - the standard streams are inherited, so the installer's own messages -- which
//     include a manual recovery report an operator has to be able to read -- reach
//     the terminal instead of being captured and re-printed;
//   - the child's status is not translated, because each of the installer's
//     statuses is a fact about the machine and flattening them would take away the
//     only thing a caller can act on.
func runInstallerScript(argv []string) error {
	if len(argv) == 0 {
		return errors.New("no command to run")
	}
	command := exec.Command(argv[0], argv[1:]...)
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	return command.Run()
}

// readOfficialAndUserCandidates is where a run's addresses come from: the
// published Cloudflare ranges, sampled under the policy's cap, and the operator's
// own list, which is never capped.
//
// The two are returned as one set carrying the official set's stale marker, because
// that is the fact a report has to show: an operator reading "12 candidates" needs
// to know whether they are today's or the last ones this build accepted.
//
// The context is the caller's, and it is the whole of the cancellation story for
// this phase: the range fetch is the only network I/O a measurement run does
// outside the prober, so a `test` whose operator pressed Ctrl-C would otherwise
// wait out the HTTP client's own timeout before it noticed.
func readOfficialAndUserCandidates(ctx context.Context, source candidateSource) (candidate.CandidateSet, error) {
	if source.Client == nil {
		return candidate.CandidateSet{}, errors.New("a candidate source needs an HTTP client")
	}
	official, err := candidate.NewCloudflareSource(source.Client, source.BaseURL, source.CachePath)
	if err != nil {
		return candidate.CandidateSet{}, err
	}
	set, err := official.Candidates(ctx, source.Limit, source.Moment)
	if err != nil {
		return candidate.CandidateSet{}, err
	}
	user, err := readUserCandidates(source.UserList)
	if err != nil {
		return candidate.CandidateSet{}, err
	}
	set.Candidates = append(set.Candidates, user...)
	return set, nil
}

// readUserCandidates reads the operator's own list. A file that is not there is
// simply no candidates of its own, which is the state of a fresh installation.
func readUserCandidates(path string) ([]candidate.Candidate, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the candidate list: %w", err)
	}
	defer func() { _ = file.Close() }()
	listed, err := candidate.ParseUserList(file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return listed, nil
}

// updateListOptions are the parsed command line of update-lists.
// defaultPreviousLockPath sits beside the lock it archives, because the two are one
// fact in two states. A previous pin stored anywhere else is a previous pin nobody
// finds, and this is the file an operator is told to look at after a bad refresh.
const defaultPreviousLockPath = "/var/lib/mosdns/lists/source-lock.previous.json"

type updateListOptions struct {
	check bool
	// automatic is the mode a scheduled run uses: report drift, then refresh what the
	// policy says to refresh. It is a mode rather than a flag on --check because the
	// two differ in what they may do -- one writes and one does not -- and a flag that
	// changed that would be a flag whose name understated it.
	automatic bool
	// policy is where the mode reads what the operator configured: --automatic reads
	// when to refresh, and both publishing paths read which of the dnsmasq source's
	// files become domestic names. It defaults to the installed policy, which is the
	// file the rest of this package renders from, so a scheduled run and a hand-run
	// render cannot disagree about what the machine is configured to do.
	policy    string
	pinRemote string
	// chinaEntries is the set of the dnsmasq source's files this machine converts.
	//
	// It travels on the options rather than as a parameter of its own because TWO
	// readers below need it and the first of them hands its options to the second:
	// refreshChinaList narrows what it resolved and then passes the same struct to
	// runPinRemote, so the set crosses that call in an argument both already take
	// rather than a third parameter on both signatures.
	//
	// A nil here means "no path has read the policy", and only runPinRemote turns
	// that into a read. It is a usable sentinel because ChinaConfEntriesFor always
	// returns at least the base entry, so a set that HAS been read is never nil.
	//
	// Nothing in this file turns a nil into a refusal, and the comment has said so
	// wrongly once: chinaEntriesFrom treats a nil `wanted` as a set naming nothing to
	// keep, so it returns an EMPTY conversion and no error. What stops a caller that
	// forgets to read the policy is the lock that run then tries to write --
	// rules.validateRef refuses a dnsmasq primary naming no files ("entries is
	// empty"), and reviewedChinaConfSubset refuses the same emptiness underneath it.
	// The run stops instead of publishing a lock that names no files at all, but it
	// is the lock's own validator that stops it, not this field and not the narrowing.
	//
	// runAutomaticLists sets it, and that is what makes a scheduled run read
	// policy.yaml exactly once: the same file says how often to refresh and which
	// files to convert, and two readings could be two different policies.
	chinaEntries []string
	// pinSource is the repository the operator named with --pin-source. It is the
	// one way to pin without reading the published lock, and therefore the way out
	// of a published lock this build refuses: a schema version 1 document, whose
	// own refusal names this flag.
	pinSource string
	// primaryPin and supplementPin are the two sources a publication carries, and
	// they are set by refreshChinaList from what it MEASURED rather than from what
	// it was asked for. The zero value of either means "take it from the published
	// lock", which is what an operator's own pin wants: a command that names no
	// source has to learn which one this machine runs, and the lock is the only
	// document that says.
	//
	// The repository is a field rather than a constant because a commit is only
	// meaningful at the repository that issued it: the same forty characters name
	// one file in one of them and nothing at all in the other. runPinRemote
	// resolves against primaryPin.Repository and never against a constant, and a
	// primaryPin that IS set is not overridable by pinSource -- an operator's flag
	// reaching past a measurement is the cross-repository bug the measurement
	// exists to prevent.
	//
	// force answers exactly one question: "the published pair disagrees with
	// itself, and I mean to publish over it anyway". It is not a general override.
	// It waives no other refusal in this command -- not the collapse guardrail,
	// not the repository allowlist, not the archive-before-publish ordering -- so
	// a flag that made every refusal here decorative is deliberately not what
	// this is.
	force         bool
	refreshRanges bool
	primaryPin    *rules.SourceRef
	supplementPin *rules.SourceRef
	sourceLock    string
	listFile      string
	// previousLock is where the outgoing pin is archived, before the new one replaces
	// it. It is a field rather than a constant used at the one place it is read,
	// because a test that exercises the archive has to be able to point it somewhere
	// that is not this project's installation.
	previousLock string
	controlLock  string
	rangesURL    string
	rangesCache  string
	// pinnedRanges and pinnedRangesLock are the snapshot a package ships and the
	// lock beside it. They are paths of this project's own installation for the
	// reason the other range paths are, and they are the two that make an
	// installation with no route to the internet possible: the origin cannot be
	// read there, nothing is published on a fresh machine, and without a pair to
	// stand in the install refuses and the router never starts.
	pinnedRanges     string
	pinnedRangesLock string
}

// parseUpdateListOptions parses and validates the command line. Exactly one of
// --check, --pin-remote HEAD and --refresh-ranges is required, they are mutually
// exclusive, and the only accepted ref is the literal HEAD: a pin names no branch,
// tag or commit, so the reviewed source is always the repository's default branch.
//
// --refresh-ranges is a mode of its own rather than a flag on either of the other
// two, and that shape is the point. The prefix list it publishes is what the
// response rewriter refuses to construct without, so an installation needs it
// before the router starts; the two modes it might have been folded into are the
// wrong carriers. `--check` is documented to write nothing and takes no lock, so
// it cannot publish, and `--pin-remote` re-pins the China list, which ruling 59
// forbids during an install.
//
// diagnostics is where the flag set's own messages go. It used to be io.Discard,
// which made `-h` and `--help` print the usage into nothing: an operator who asked
// for help got "flag: help requested" and no flags, and an unknown flag produced a
// diagnostic that did not say which flags existed. It is the command's own stderr
// rather than a fresh writer, so the usage lands where everything else this command
// says lands and a caller that captures stderr captures the usage with it.
func parseUpdateListOptions(diagnostics io.Writer, args []string) (updateListOptions, error) {
	flags := flag.NewFlagSet("update-lists", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	// The --check description has to say what the command now reports, not only
	// what it reported when the flag was written: the ranges half of the report is
	// the half that says whether the prefix list the rewriter refuses to start
	// without is actually on disk, and the man page inherits this string rather
	// than a second copy of it.
	automatic := flags.Bool("automatic", false, "act on the policy's lists.china.automatic and lists.cloudflare.automatic: always report drift, and then refresh what the policy says to refresh, which by default is nothing at all. The mode a scheduled run uses")
	// The --policy description names both modes that read the file, because one of
	// them used not to. It says which files of the dnsmasq source become domestic
	// names rather than "the settings", so an operator who turns a switch off can see
	// from `--help` which path is the one that has to be able to read it.
	policy := flags.String("policy", defaultPolicyPath, "path to the policy YAML file, read by --automatic to decide what to refresh and by --pin-remote to decide which files of the dnsmasq source become domestic names")
	check := flags.Bool("check", false, "report whether the pinned sources have changed, and report the published Cloudflare ranges read from disk without requesting them; writes nothing and takes no lock. A published list is built from two repositories, so the report names both and the verdict covers both: `up-to-date: false` when either has moved on. It cannot publish a missing prefix list: that is what --refresh-ranges is for")
	pinRemote := flags.String("pin-remote", "", "publish the named commit: HEAD for the current reviewed default-branch commit, or a full 40-character commit to publish that one instead -- which is how a pin accepted by mistake is undone")
	pinSource := flags.String("pin-source", "", "name the reviewed repository to pin from. Without it the repository is the one this machine published, or -- on a machine with nothing published -- the reviewed primary `"+rules.RepositoryChina+"`; `"+rules.RepositoryV2Fly+"` is the fallback and is how you ask for it by name on a machine that has nothing installed. On a machine whose lock already names a supplement it is refused: that source cannot travel beside a `"+rules.RepositoryV2Fly+"` primary, which already carries every rule kind a supplement contributes. With the flag the pin does not read the published lock at all, which is the way out of a published lock this build refuses -- a schema version 1 document, whose own refusal names this flag")
	force := flags.Bool("force", false, "publish over a published pair that disagrees with itself -- a list whose digest the lock beside it does not record. That is the state a crash between this command's two renames leaves behind, and it is refused without this flag because nothing here archives the list, so publishing over it destroys the only trace of what was on disk. This waives NOTHING else: a collapsed list, an unreviewed repository and a lock that cannot be read are refused with or without it")
	refreshRanges := flags.Bool("refresh-ranges", false, "fetch the published Cloudflare ranges and publish their prefix list; measures nothing and spends no bandwidth budget, so it is the mode an installation runs before the router starts")
	sourceLock := flags.String("source-lock", defaultSourceLockPath, "path to the source lock")
	listFile := flags.String("list-file", defaultListFilePath, "path to the converted list")
	previousLock := flags.String("previous-lock", defaultPreviousLockPath, "path the outgoing pin is archived to before a new one replaces it, so a pin accepted by mistake can be published again")
	controlLock := flags.String("control-lock", defaultControlLockPath, "path to the shared control lock")
	rangesURL := flags.String("ranges-url", candidate.DefaultCloudflareBaseURL, "the published Cloudflare range document")
	rangesCache := flags.String("ranges-cache", candidate.DefaultCloudflareCachePath, "where the published range document is cached; its prefix list is written beside it")
	pinnedRanges := flags.String("pinned-ranges", candidate.DefaultPinnedSnapshotPath, "the range document snapshot this package ships, published when the origin cannot be read and this machine has published none of its own; a snapshot that does not verify is a refusal")
	pinnedRangesLock := flags.String("pinned-ranges-lock", candidate.DefaultPinnedSnapshotLockPath, "the lock that accounts for the pinned snapshot: its endpoint, its revision, when it was taken, and the two digests of it")
	if err := flags.Parse(args); err != nil {
		return updateListOptions{}, err
	}
	if flags.NArg() != 0 {
		return updateListOptions{}, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	// --pin-source is validated before the mode is chosen, so that naming an
	// unreviewed repository is refused as an unreviewed repository rather than as
	// a command that happens to be missing a mode, and so that naming it with no
	// pin says which flag it needs instead of only listing the modes.
	selectedSource := strings.TrimSpace(*pinSource)
	if selectedSource != "" && !rules.KnownRepository(selectedSource) {
		// The repository is checked against the reviewed list rather than a shape,
		// because the value is a repository name and a well-formed stranger is the
		// case the allowlist exists to refuse. It is checked HERE, where a caller
		// supplies it, rather than by the fetch that would build a URL from it.
		return updateListOptions{}, fmt.Errorf("--pin-source %q is not a reviewed source: %q or %q",
			selectedSource, rules.RepositoryV2Fly, rules.RepositoryChina)
	}
	if selectedSource != "" && strings.TrimSpace(*pinRemote) == "" {
		// --pin-source names the source FOR a pin, so naming it without asking for
		// one is a command that would do nothing. Saying so is better than
		// accepting it and letting an operator believe a pin happened.
		//
		// The raw flag is what this reads, not the normalized ref: --pin-remote
		// HEAD becomes the empty string above, so the normalized value cannot tell
		// "no pin was asked for" from "the default branch was".
		return updateListOptions{}, fmt.Errorf("--pin-source names the repository for a pin, so it requires --pin-remote %s or a commit", pinRef)
	}
	modes := 0
	for _, selected := range []bool{*automatic, *check, *pinRemote != "", *refreshRanges} {
		if selected {
			modes++
		}
	}
	switch {
	case modes == 0:
		return updateListOptions{}, errors.New("one of --automatic, --check, --pin-remote HEAD or --refresh-ranges is required")
	case modes > 1:
		return updateListOptions{}, errors.New("--automatic, --check, --pin-remote and --refresh-ranges are mutually exclusive")
	}
	// HEAD is normalized to the empty string here rather than carried, so there is
	// one question in the code -- "which commit did the caller name?" -- instead of a
	// literal compared in the parser and a different assumption in the runner.
	selectedPin := strings.TrimSpace(*pinRemote)
	if selectedPin == pinRef {
		selectedPin = ""
	}
	if selectedPin != "" && !isFullCommit(selectedPin) {
		return updateListOptions{}, fmt.Errorf("--pin-remote accepts %s or a full 40-character commit, not %q",
			pinRef, selectedPin)
	}
	for _, path := range []struct{ name, value string }{
		{"--policy", *policy},
		{"--source-lock", *sourceLock},
		{"--list-file", *listFile},
		{"--previous-lock", *previousLock},
		{"--control-lock", *controlLock},
		{"--ranges-url", *rangesURL},
		{"--ranges-cache", *rangesCache},
		{"--pinned-ranges", *pinnedRanges},
		{"--pinned-ranges-lock", *pinnedRangesLock},
	} {
		if strings.TrimSpace(path.value) == "" {
			return updateListOptions{}, fmt.Errorf("%s must not be empty", path.name)
		}
	}
	return updateListOptions{
		check:            *check,
		automatic:        *automatic,
		policy:           *policy,
		pinRemote:        selectedPin,
		pinSource:        selectedSource,
		force:            *force,
		refreshRanges:    *refreshRanges,
		sourceLock:       *sourceLock,
		listFile:         *listFile,
		previousLock:     *previousLock,
		controlLock:      *controlLock,
		rangesURL:        *rangesURL,
		rangesCache:      *rangesCache,
		pinnedRanges:     *pinnedRanges,
		pinnedRangesLock: *pinnedRangesLock,
	}, nil
}

// isFullCommit reports whether ref is a complete commit id: forty lower-case hex
// characters, nothing shorter and nothing longer.
//
// Lower case because that is what ParseSourceLock requires of a lock's commit and
// therefore what a lock carrying this string can be read back as. Accepting an
// abbreviation would mean accepting a string no lock in this package can hold.
func isFullCommit(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	for index := 0; index < len(ref); index++ {
		if !strings.ContainsRune("0123456789abcdef", rune(ref[index])) {
			return false
		}
	}
	return true
}

func runUpdateLists(ctx context.Context, args []string, stdout, stderr io.Writer, services services) int {
	// The flag set writes its own diagnostics to stderr rather than discarding
	// them, so `-h` reaches the operator. The usage goes to stderr and not stdout
	// because `-h` is a usage error here: it names no mode, and every mode in this
	// command either writes or reaches the network.
	options, err := parseUpdateListOptions(stderr, args)
	if err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitInvalidCLI
	}
	switch {
	case options.automatic:
		return runAutomaticLists(ctx, options, stdout, stderr, services)
	case options.check:
		// The entry set is read HERE, at the call, and not inside runCheckLists.
		// That function is called a second time by --automatic, which has already
		// read the policy and carries the set on its options; a read inside the
		// report would read the same file twice on that path and could act on two
		// different policies, which is the one thing the single file exists to
		// prevent. Leaving it nil here is therefore a caller's mistake, not a case
		// to serve -- the check is the only other caller, and the unattended path
		// has filled it in.
		//
		// The nil test is kept because it costs nothing and the alternative is a
		// report that compares against an empty set and calls every machine
		// drifted, which is a false verdict rather than a missing one.
		if options.chinaEntries == nil {
			entries, err := chinaEntriesFromPolicy(services, options)
			if err != nil {
				writeCLIError(stderr, "%v", err)
				return exitInvalidCLI
			}
			options.chinaEntries = entries
		}
		return runCheckLists(ctx, options, stdout, stderr, services)
	case options.refreshRanges:
		return runRefreshRanges(ctx, options, stdout, stderr, services)
	default:
		return runPinRemote(ctx, options, stdout, stderr, services)
	}
}

// runCheckLists reports whether the sources the gateway runs on are still the ones
// the remote publishes. It writes nothing and takes no lock, so a daily check never
// disturbs a running gateway. The report is assembled first and written only once it
// is complete, so a check that fails half way through says so instead of leaving a
// partial report behind.
//
// The published pair is read without the control lock, deliberately. Holding the
// lock is what a pin does, and a pin on the same host is a handful of writes; a daily
// check that took the lock would have to either block that pin or be skipped whenever
// anything else was publishing, so it would stop being the check an operator can run
// at any time. The consequence of reading unlocked is that a check can observe a
// half-applied pair, and it is fail-closed about that: ReadPublishedPair refuses a
// pair whose list and lock do not describe each other, the check reports the refusal
// on stderr and exits 3, and it never concludes "up-to-date" from a pair it could not
// verify. A transient exit 3 is the correct answer for a check that caught a
// publication in flight.
//
// BOTH pinned sources are asked and the verdict covers both. A v2 lock records a
// primary and optionally a supplement, and the report used to be assembled from the
// primary alone -- so a machine whose v2fly supplement had moved on was reported
// `up-to-date: true`, and a machine published with no supplement at all (the degraded
// pair pinSupplement leaves behind when the v2fly repository is unreachable) was
// reported in a shape identical to a healthy pair's. `up-to-date:` is the line
// mosdns-list-check.timer acts on, so a verdict covering half its subject is worse
// than no verdict: the operator acts on it. Each source is resolved at its OWN
// repository, because a commit id is only meaningful in the repository that issued
// it, and a failure to reach EITHER one is the same fail-closed answer as a failure to
// reach the primary.
//
// AND the entry set, which is the third input and not a commit at all. It arrives on
// options.chinaEntries, filled by the caller: runUpdateLists reads the policy for the
// `--check` mode and runAutomaticLists has already read it, so this function never
// reads a policy itself and an unattended run never reads one twice. A nil set would
// compare as drifted, which is the fail-closed direction; it is a caller's mistake
// rather than a state a machine can be in.
func runCheckLists(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	published, _, found, err := rules.ReadPublishedPair(options.sourceLock, options.listFile)
	if err != nil {
		// This is the first thing an unattended run does, so it is the refusal an
		// operator meets when a migration leaves a lock this build cannot read --
		// and --automatic stops here, before it ever reaches the refresh. It
		// names the flag for the same reason the pin's refusal does: the state it
		// describes has exactly one way out, and a message that does not name it
		// leaves the operator to find it.
		writeCLIError(stderr, "update-lists: %v. Name the source to publish with "+
			"`mosdns-cdnctl update-lists --pin-remote HEAD --pin-source %s` (or %q)",
			err, rules.RepositoryV2Fly, rules.RepositoryChina)
		return exitStateUnavailable
	}
	if !found {
		// The repository named is the default a pin would use anyway, so following this
		// advice cannot take the operator somewhere the command would not have gone
		// on its own. `--pin-source` still overrides it, which is how an operator
		// who wants the fallback says so.
		writeCLIError(stderr, "update-lists: no pinned China domain list at %s, nothing to compare against; pin one with update-lists --pin-remote HEAD --pin-source %s", options.sourceLock, rules.RepositoryChina)
		return exitStateUnavailable
	}

	client := services.newHTTPClient()
	var report bytes.Buffer
	// The report names every source the lock on disk says the list was built from,
	// and the drift check asks each of those repositories whether it has moved on. A
	// check that asked a hardcoded repository would answer "up to date" about a
	// source this list was not built from, as soon as the two differ.
	writeReportLine(&report, "repository: %s\n", published.Primary.Repository)
	if published.Primary.Entry != "" {
		writeReportLine(&report, "entry: %s\n", published.Primary.Entry)
	}
	// A source that is three named files has no single entry, and reporting an
	// empty field would be a report that looks complete and says nothing.
	//
	// It used to be spelled `entries:` here, and that key is gone rather than
	// explained: `published-entries:` below prints the same string byte for byte,
	// because the schema makes the two keys coincide. A lock this build can read
	// is either a dnsmasq primary, which names a set and no single entry, or a
	// v2fly ref, which names one entry and no set -- validateRef refuses every
	// other shape -- so the set is printed exactly in the case where the pair is
	// printed. A reader given two identical lines cannot tell which of them is
	// what the policy asks for, and `entries:` sitting beside `desired-entries:`
	// invites reading it as a third quantity. Nothing is lost: `grep entries:`
	// still finds the set, inside `published-entries:`.
	writeReportLine(&report, "locked-commit: %s\n", published.Primary.Commit)
	writeReportLine(&report, "locked-archive-sha256: %s\n", published.Primary.SHA256)
	reportSupplement(&report, published)
	writeReportLine(&report, "locked-list-sha256: %s\n", published.ListSHA256)

	// The entry set is the third thing this report can be wrong about. The other
	// two are commits; this one is a set the operator chose, and a report that
	// only judged commits says `up-to-date: true` about a machine whose list still
	// carries a category it was just told to stop including. That is not a
	// hypothetical: `--automatic` republishes on exactly this change, so a machine
	// the timer had already fixed was being called current by the check that
	// reports on it.
	//
	// Both sets are printed, each in its own order, rather than one of them plus a
	// verdict. The two orders are genuinely different on this project's own shipped
	// pair -- the lock records the files the way it was pinned, the policy's set is
	// built in the order the switches are declared -- and a reader who has to diff
	// two reports by hand is doing the job the report exists to do. The VERDICT
	// compares them as sets, which is the only thing about them that means
	// anything: the converter merges the files and sorts the result.
	//
	// Only for the dnsmasq primary. The switches name files of THAT repository, and
	// a machine published from the v2fly fallback carries one entry of the other
	// one and no set at all, so the comparison has nothing on one side to be about.
	// Printing it there would report drift on every fallback machine forever, on a
	// list that is exactly what that machine asked for.
	entriesDrifted := false
	if published.Primary.Repository == rules.RepositoryChina {
		desired := options.chinaEntries
		writeReportLine(&report, "desired-entries: %s\n", strings.Join(desired, " "))
		writeReportLine(&report, "published-entries: %s\n", strings.Join(published.Primary.Entries, " "))
		entriesDrifted = !sameEntrySet(desired, published.Primary.Entries)
	}

	// The Cloudflare ranges are reported here, in the same report, and they cost
	// no request: ReadPublished reads the two artifacts off the disk and says
	// whether they are there and whether they agree. The check already makes a
	// request for the China list's sake, and a report that reached a third origin
	// to say "the file is there" would be a request whose only effect is to be
	// able to fail -- and a daily timer acting on this report would then fail on
	// an API outage while the files it is reporting about are perfectly fine.
	reportRanges(&report, options, services.now())

	remote, err := rules.ResolveCommit(ctx, client, published.Primary.Repository, "")
	if err != nil {
		// The half of this report that was read off the disk goes out on the
		// failure path, and this is why. It needed no request, and the machine
		// this project makes installable without a route to the internet is
		// precisely the machine on which the request above cannot be made: a daily
		// timer acting on this report would otherwise say only "the China source
		// could not be read" there, forever, and the one snapshot the package
		// ships would never be measured at all.
		//
		// It goes to STDERR and stdout stays empty, because the property this
		// command already holds -- stdout carries a complete answer or nothing --
		// is what stops a reader treating half a report as a verdict. The status is
		// the one it always was: the check could not do its job.
		_, _ = stderr.Write([]byte("update-lists: " + err.Error() + "\n" +
			"update-lists: what was read from the disk, which did not depend on that request:\n"))
		_, _ = stderr.Write(report.Bytes())
		return exitStateUnavailable
	}
	writeReportLine(&report, "remote-commit: %s\n", remote.Primary.Commit)

	// The second source is resolved at its own repository, and only when the lock
	// names one: a fallback publication has none, and a check that asked a
	// repository the machine does not publish from would be reporting on a source
	// this list was not built from.
	var supplementRemote string
	if published.Supplement != nil {
		resolved, err := rules.ResolveCommit(ctx, client, published.Supplement.Repository, "")
		if err != nil {
			// The same answer as above, and for the same reason: this machine
			// cannot be told whether its second source has moved on, so it cannot be
			// given a verdict. Reporting `up-to-date: true` off the primary alone is
			// exactly the blindness this line exists to remove.
			_, _ = stderr.Write([]byte("update-lists: " + err.Error() + "\n" +
				"update-lists: what was read from the disk, which did not depend on that request:\n"))
			_, _ = stderr.Write(report.Bytes())
			return exitStateUnavailable
		}
		supplementRemote = resolved.Primary.Commit
		writeReportLine(&report, "supplement-remote-commit: %s\n", supplementRemote)
	}

	// The verdict covers every source the lock names. Each is judged against its own
	// locked commit, and each reports its own drift: "up-to-date: false" with no
	// indication of which source moved sends the operator to the wrong repository.
	primaryDrifted := remote.Primary.Commit != published.Primary.Commit
	supplementDrifted := published.Supplement != nil && supplementRemote != published.Supplement.Commit
	if !primaryDrifted && !supplementDrifted && !entriesDrifted {
		// Every remote still publishes the commit this machine was built from, and the
		// published list still names the entries the operator's switches select, so
		// no archive is fetched at all -- on either source. An entry-set drift takes
		// the other branch even with every commit standing still, and that branch
		// reports only the commit digests a pin would record, which is the honest
		// half of the answer: the list to fetch is a REPUBLICATION of what is on
		// disk, not a new archive.
		writeReportLine(&report, "up-to-date: true\n")
		return writeReport(stdout, stderr, report.Bytes())
	}
	if primaryDrifted {
		// The remote has moved on. The archive is read in memory only to report the
		// digest the new pin would record; nothing is accepted here.
		drifted, err := rules.ResolveHEAD(ctx, client, published.Primary.Repository)
		if err != nil {
			writeCLIError(stderr, "update-lists: %v", err)
			return exitStateUnavailable
		}
		writeReportLine(&report, "remote-archive-sha256: %s\n", drifted.Primary.SHA256)
	}
	if supplementDrifted {
		// The same, for the source that actually moved. Resolving it again is one
		// request on a run that is already reporting drift, and it is the digest the
		// refresh would verify -- a verdict that names a moved commit without the
		// document behind it is half an answer.
		drifted, err := rules.ResolveHEAD(ctx, client, published.Supplement.Repository)
		if err != nil {
			writeCLIError(stderr, "update-lists: %v", err)
			return exitStateUnavailable
		}
		writeReportLine(&report, "supplement-remote-archive-sha256: %s\n", drifted.Primary.SHA256)
	}
	writeReportLine(&report, "up-to-date: false\n")
	return writeReport(stdout, stderr, report.Bytes())
}

// reportSupplement writes what the lock on disk says about the list's second source.
//
// It reports the ABSENCE as a field rather than by leaving lines out. A report that
// prints four supplement lines when there is one and nothing at all when there is not
// cannot be told apart from a report about a different source: the degraded pair this
// command itself publishes -- the primary alone, left behind when the v2fly repository
// was unreachable -- used to produce a report identical in shape to a healthy pair's.
// Nothing in it noticed that the ~70 rules only the second source can express were
// gone, which is what the `supplement-missing` line is for.
//
// The missing line is conditional on the PRIMARY, because the two absences mean
// opposite things. Beside a dnsmasq primary a supplement is required: the syntax that
// primary is written in cannot say a `full:` or a `regexp:` rule, so their absence is
// seventy names this machine is not matching, and the line names the command that puts
// them back. Beside a v2fly primary there is nothing to repair: that source already
// carries every rule kind a supplement could contribute, which is why a lock naming
// one beside it is refused, so a fallback publication's `supplement-present: false` is
// a fact about the machine and not a fault in it.
func reportSupplement(report *bytes.Buffer, published rules.SourceLock) {
	if published.Supplement == nil {
		writeReportLine(report, "supplement-present: false\n")
		if published.Primary.Repository == rules.RepositoryChina {
			writeReportLine(report, "supplement-missing: the %s primary cannot express the %s rules "+
				"only %s contributes, so this machine's list holds none of them. Publish one with "+
				"`mosdns-cdnctl update-lists --pin-remote HEAD` once that repository is reachable; an "+
				"unattended refresh does the same, but only where lists.china.automatic is on\n",
				published.Primary.Repository, strings.Join(rules.SupplementKinds(), " and "), rules.RepositoryV2Fly)
		}
		return
	}
	writeReportLine(report, "supplement-present: true\n")
	writeReportLine(report, "supplement-repository: %s\n", published.Supplement.Repository)
	writeReportLine(report, "supplement-commit: %s\n", published.Supplement.Commit)
	writeReportLine(report, "supplement-archive-sha256: %s\n", published.Supplement.SHA256)
	if len(published.Supplement.Kinds) > 0 {
		// The kinds are what the dnsmasq syntax cannot express, so they are what a
		// reader counts the missing rules by. A lock with none is refused on
		// publication, so this is a shape ReadPublishedPair would not have returned;
		// the guard is here so the line is never written empty, which would read as a
		// supplement contributing nothing.
		writeReportLine(report, "supplement-kinds: %s\n", strings.Join(published.Supplement.Kinds, " "))
	}
}

// reportRanges writes what the two published range artifacts currently hold into
// a check's report.
//
// It is deliberately separate from the China half and deliberately silent about
// the origin. The China half answers "has the source this gateway runs on moved",
// which is a question only the origin can answer; the ranges half answers "is the
// file the rewriter refuses to start without actually there, and does it still
// describe the envelope beside it", which is a question the disk answers. A check
// that fetched the ranges to compare them would publish nothing -- it is
// report-only -- so the request would buy a fresh number nobody stores and a new
// way for a daily timer to fail.
//
// The absence of a prefix list is reported rather than treated as a failure. It is
// a fact about the installation, not about the check's ability to do its job, and the
// check still exits 0 on drift per ruling 50; a reader that wants a refusal
// asks for one with `update-lists --refresh-ranges`, which is the only command
// here that writes.
//
// The pin the package ships is reported in the same breath, and it is the second
// half of what this report exists for. The published artifacts answer "is the
// file the rewriter refuses to start without actually there"; the pin answers
// "how old is the artefact this package was built with, and is what is published
// still the same document", which is a question with a silent wrong answer -- a
// machine that has been reinstalled from the same package for a year looks
// exactly like a healthy one.
func reportRanges(report *bytes.Buffer, options updateListOptions, now time.Time) {
	published, err := candidate.ReadPublished(options.rangesCache)
	if err != nil {
		// A path that cannot be read at all is a question this report cannot
		// answer, and it is stated as one rather than as an absence.
		writeReportLine(report, "ranges-unreadable: %v\n", err)
		reportPinDrift(report, options, now, candidate.PublishedRanges{})
		return
	}
	writeReportLine(report, "ranges-cache: %s\n", published.CachePath)
	writeReportLine(report, "ranges-prefix-list: %s\n", published.PrefixPath)
	writeReportLine(report, "ranges-published: %t\n", published.Present)
	if !published.Present {
		writeReportLine(report, "ranges-missing: %s\n", published.Missing)
		reportPinDrift(report, options, now, published)
		return
	}
	writeReportLine(report, "ranges-consistent: %t\n", published.Consistent)
	writeReportLine(report, "ranges-prefixes: %d\n", published.Prefixes)
	writeReportLine(report, "ranges-prefix-list-sha256: %s\n", published.SHA256)
	writeReportLine(report, "ranges-published-document-sha256: %s\n", published.DocumentSHA256)
	reportPinDrift(report, options, now, published)
}

// reportPinDrift states what the package's shipped snapshot holds, how old it is,
// and whether the document this machine published is the same one.
//
// The comparison is between the two documents' own digests rather than between
// the published prefix list and a rendered copy of the pin, because the published
// list is a rendering of the envelope beside it and the question is which
// document that envelope holds. A machine that refreshed its ranges online reports
// drift from the package's pin, and that is the healthy case: it has today's
// ranges and the package carries an older snapshot. Reporting it as the same
// would be the false claim that a re-pin had happened.
//
// An unusable pin gets no drift line at all rather than a `false` one. There is
// nothing to compare against, and a report that said "no drift" about a snapshot
// it could not read would be the one report an operator would act on by mistake.
func reportPinDrift(report *bytes.Buffer, options updateListOptions, now time.Time, published candidate.PublishedRanges) {
	paths := candidate.PinnedSnapshotPaths{Snapshot: options.pinnedRanges, Lock: options.pinnedRangesLock}
	writeReportLine(report, "ranges-pin: %s\n", paths.Snapshot)
	writeReportLine(report, "ranges-pin-lock: %s\n", paths.Lock)
	pin, err := candidate.ReadPinnedSnapshot(paths)
	if err != nil {
		writeReportLine(report, "ranges-pin-verified: false\n")
		writeReportLine(report, "ranges-pin-unusable: %v\n", err)
		return
	}
	writeReportLine(report, "ranges-pin-verified: true\n")
	writeReportLine(report, "ranges-pin-source: %s\n", pin.Source)
	writeReportLine(report, "ranges-pin-sha256: %s\n", pin.SHA256)
	writeReportLine(report, "ranges-pin-revision: %s\n", pin.Revision)
	writeReportLine(report, "ranges-pin-pinned-at: %s\n", pin.FetchedAt.UTC().Format(time.RFC3339))
	writeReportLine(report, "ranges-pin-age: %s\n", pinAge(now, pin.FetchedAt))
	writeReportLine(report, "ranges-pin-prefixes: %d\n", pin.Prefixes)
	writeReportLine(report, "ranges-pin-prefix-list-sha256: %s\n", pin.PrefixListSHA256)
	writeReportLine(report, "ranges-pin-document-sha256: %s\n", digestOfDocument(pin.Body))
	if !published.Present {
		// Nothing is published, so there is no drift to measure and no document
		// to drift from. The pin is still reported, because its age is the fact an
		// operator has to be able to see.
		return
	}
	if published.DocumentSHA256 == digestOfDocument(pin.Body) {
		writeReportLine(report, "ranges-pin-drift: none\n")
		return
	}
	writeReportLine(report, "ranges-pin-drift: published-differs\n")
}

// digestOfDocument is the digest of a range document's own bytes, which is what
// two documents are compared by. The two sides of a drift comparison have to be
// digested the same way or the comparison is a coin toss, and one of them is
// digested inside internal/candidate, so the function is named here rather than
// reached for: the alternative is a report comparing a body against a re-encoding
// of itself and calling the result no drift.
func digestOfDocument(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// runPinRemote accepts the current reviewed default-branch commit and publishes
// the list and the lock that describes it.
//
// The download and the conversion happen before the control lock is taken, so a
// slow origin never keeps the router's control operations out. Under the lock
// the published pair is read again, so a pair that changed or was broken while
// the download was in flight is refused rather than overwritten, and only then is
// the new pair written.
// runAutomaticLists is the mode a scheduled run uses. It is a mode of its own rather
// than a flag on --check because the two may do different things: this one writes,
// that one documents that it writes nothing.
//
// The order is the design. The drift report is produced first and unconditionally,
// because it is the only place this machine's answer about its own source is written
// down, and a machine that has turned unattended refreshing on must not thereby stop
// being told. Then exactly what the policy says to refresh is refreshed, which by
// default is nothing at all: with both switches off this function does precisely what
// --check did, so turning the feature on and off changes the configuration rather than
// the machine.
// ruleCount renders a rule count as the sentence an operator reads, with the plural
// right. It is here rather than inline because the refusal is quoted in a man page and
// a message that says "1 rules" is a message nobody believes.
func ruleCount(count int) string {
	if count == 1 {
		return "1 rule"
	}
	return fmt.Sprintf("%d rules", count)
}

// chinaEntriesFromPolicy reads the entry set this machine wants, from the policy the
// command already reads for its schedule.
//
// A switch is CONTENT -- which of the primary source's files become domestic names
// -- and `automatic` is TIME. Reading both from one file is what keeps them
// orthogonal: a machine refreshing nightly and a machine that has turned google off
// do the same work, and the second simply publishes a list without it. There is
// therefore nothing to arbitrate between a flag and a policy, because a switch is
// not a policy that can lose an argument -- it is a conversion parameter, and every
// path that produces a list converts by it.
//
// A policy that cannot be read is a refusal rather than a default. Guessing here
// publishes a list that is quietly missing a category of domestic names, and
// nothing about that is visible to the operator afterwards: the pin exits 0, the
// list converts, and the only symptom is that some domestic domains take the
// foreign branch.
func chinaEntriesFromPolicy(services services, options updateListOptions) ([]string, error) {
	policy, err := services.loadPolicy(options.policy)
	if err != nil {
		return nil, fmt.Errorf("update-lists: the policy at %s could not be read, so which entries to "+
			"convert is unknown, and guessing would publish a list that is quietly missing a "+
			"category of domestic names: %w", options.policy, err)
	}
	return rules.ChinaConfEntriesFor(policy.Lists.China.GoogleEnabled(), policy.Lists.China.AppleEnabled()), nil
}

// chinaEntriesFrom narrows a resolved entry set to the ones this machine converts.
//
// Narrowing, never widening: a set the policy does not name is not something this
// machine converts, so the operator's switches can only remove. The order of what
// survives is the RESOLVED order, not the wanted order, so with every switch on the
// result is the reviewed set byte for byte and the lock this command writes is the
// document it wrote before.
//
// The other direction is a refusal rather than a shorter list, and that is the whole
// asymmetry. Removing an entry the operator switched off is the feature; removing
// one they left on is this exact command's stated worst outcome -- a publication
// that is quietly missing a category of domestic names, exit 0, nothing in the
// report -- and a shorter list is the one failure nothing downstream reports: the
// base file is 99.75%% of the list, so a set that lost it converts, publishes and
// ships. So a name the policy asked for that the resolution does not carry stops
// the run rather than being trimmed away.
//
// Nothing can produce one today: a resolution of the dnsmasq source names the whole
// reviewed set (rules.entriesFor) and the policy's set is a subset of it by
// construction (rules.ChinaConfEntriesFor). The check is here because that is an
// arrangement between two packages rather than a type the compiler checks, and the
// cost of being wrong is a list that routes almost every domestic name abroad.
func chinaEntriesFrom(resolved, wanted []string) ([]string, error) {
	keep := make(map[string]bool, len(wanted))
	for _, entry := range wanted {
		keep[entry] = true
	}
	var missing []string
	for _, entry := range wanted {
		if !slices.Contains(resolved, entry) {
			missing = append(missing, entry)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the policy names %v as the files to convert, and the entry set this run "+
			"resolved to (%v) does not carry them, so publishing would drop a category of domestic "+
			"names with nothing in the exit code to notice it", missing, resolved)
	}
	kept := make([]string, 0, len(wanted))
	for _, entry := range resolved {
		if keep[entry] {
			kept = append(kept, entry)
		}
	}
	return kept, nil
}

// sameEntrySet reports whether two entry sets name the same files, in any order.
//
// Order is not part of the question. The converter merges each named file and
// sorts the result, so a set written the other way round converts to the same
// list, byte for byte -- and the sets really do differ in order on a machine that
// has just upgraded: the pair this package ships records the entries the way it
// was pinned, while ChinaConfEntriesFor builds the set in the order the optional
// entries are declared. A positional comparison would call every one of those
// machines drifted on its first run of the new build, which is the loudest way to
// spend an operator's trust on a fact that is not one.
//
// Multiplicity is counted rather than ignored because a set that names one file
// twice is not the same set as one that names it once, even though the converter
// would merge it the same way. The parser refuses that lock before a report is
// assembled, so this cannot be reached in production -- which is the reason the
// predicate holds to it rather than leaving it to whichever comparison was
// written first.
func sameEntrySet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, entry := range a {
		counts[entry]++
	}
	for _, entry := range b {
		counts[entry]--
	}
	for _, n := range counts {
		if n != 0 {
			return false
		}
	}
	return true
}

func runAutomaticLists(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	// Loaded before anything is fetched, and refused before anything is written. The
	// policy is what says whether to refresh and which of the primary source's files
	// become rules, so a run that could not read it has no business resolving a commit
	// -- and a policy that does not parse is an operator typo, not a condition to
	// refresh anyway with the old settings.
	//
	// Read through services rather than through config.Load directly, which is what
	// production does anyway and what every other reader of a policy here does. More
	// to the point it is what makes ONE read enough: the entry set is put on the
	// options below and carried to the pin this refresh ends in, so an unattended run
	// and a hand-run pin cannot disagree because one of them read the file twice and
	// the file changed in between.
	policy, err := services.loadPolicy(options.policy)
	if err != nil {
		writeCLIError(stderr, "update-lists --automatic: %v", err)
		return exitInvalidCLI
	}
	// Turning the refresh off does not turn the switches off: `automatic` is TIME and
	// these are CONTENT, so a machine that refreshes nightly and a machine that turned
	// google off do the same work and the second publishes a list without it. The set
	// is computed whether or not anything is refreshed, because the report below has
	// to describe the machine the operator configured rather than the one the switch
	// happened to leave switched.
	options.chinaEntries = rules.ChinaConfEntriesFor(
		policy.Lists.China.GoogleEnabled(), policy.Lists.China.AppleEnabled())

	// A machine with no China list at all is the one state the report below cannot
	// describe: the check refuses a machine that has nothing to compare against, and
	// a refusal would stop the refresh before it ever ran. So with the China switch
	// on, a machine that has nothing is INSTALLED FIRST and the report then
	// describes the pair that publication left behind.
	//
	// Installed, and specifically the PRIMARY. The fallback is what this project
	// falls back TO; a fresh install that took it would be running an eighth of the
	// list for as long as it lived. publishPrimaryOrFallback asks the primary whether
	// it can be reached and publishes the fallback only when it cannot, so "this
	// machine had nothing" never means "this machine gets the small list".
	//
	// The decision is made HERE rather than inside the refresh because this is where
	// the policy is known: an operator who turned the refresh off has not asked for
	// anything to be installed, and one who turned it on has. The read is the one
	// question that decides it -- is there anything here at all -- and a pair this
	// build cannot read is not "nothing": the check below refuses that with the
	// command that gets past it.
	if policy.Lists.China.Automatic {
		if _, _, found, readErr := rules.ReadPublishedPair(options.sourceLock, options.listFile); readErr == nil && !found {
			if code := publishPrimaryOrFallback(ctx, options, stdout, stderr, services); code != exitSuccess {
				return code
			}
		}
	}
	if code := runCheckLists(ctx, options, stdout, stderr, services); code != exitSuccess {
		return code
	}
	if policy.Lists.China.Automatic {
		if code := refreshChinaList(ctx, options, stdout, stderr, services); code != exitSuccess {
			return code
		}
	}
	if policy.Lists.Cloudflare.Automatic {
		refreshed := options
		refreshed.refreshRanges = true
		if code := runRefreshRanges(ctx, refreshed, stdout, stderr, services); code != exitSuccess {
			return code
		}
	}
	return exitSuccess
}

// refreshChinaList re-pins the China list unattended, and refuses a source that has
// collapsed.
//
// The digest cannot catch this. An upstream commit whose list is a fraction of its
// former size verifies perfectly, because it really is the upstream document -- what
// it changes is how many names take the foreign branch, and nobody reviewed that. So a
// collapse is refused, loudly, with both counts in the message, and nothing is
// written: publishing that commit afterwards is then one deliberate command an
// operator runs having read the diff.
//
// The threshold is 95% retained, and it is applied to each source against that
// source's own published count. A hand-curated list does lose domains now and then,
// and a guard that trips on that is a guard that means never updating -- which is the
// same as leaving the switch off, with more machinery and a false promise.
//
// Everything that can fail happens before anything is written: the pair is read, the
// remote is resolved, the archive is fetched and converted, and only then is the size
// compared. A machine with no route out therefore fails without having touched the
// pin, the list, or the rollback archive.
//
// The two sources are followed SEPARATELY, each against its own repository and its
// own HEAD, and each is measured against its own previously published count. A commit
// is only meaningful at the repository that issued it, so the supplement is never
// re-resolved from the primary's side; and a list is a union of two sets whose sizes
// say nothing about either, so neither is compared against the union.
func refreshChinaList(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	// Retained as a fraction of the rules a source published on this machine. It is
	// a fraction and not a difference because a list of 8000 rules and a list of 200
	// are not comparable by subtraction, and a fixed count would refuse the second for
	// the wrong reason.
	const minimumRetained = 0.95

	pinned, current, found, err := rules.ReadPublishedPair(options.sourceLock, options.listFile)
	if err != nil {
		// An unattended run cannot ask which source to install, so it stops here
		// -- and the pair it cannot read is exactly the state a schema migration
		// leaves behind. The refusal therefore names the command an operator runs
		// to get past it: a scheduled job that says only what is wrong leaves the
		// operator to work out that the answer is a flag, and the path from "my
		// daily refresh is failing" to the fix is exactly the one Review Focus 2
		// is about. It names the flag, not a command that would refuse the same
		// lock this message is describing.
		writeCLIError(stderr, "update-lists: %v. An unattended refresh cannot choose which source to "+
			"install, so a published pair it cannot read stops it. Name the source with "+
			"`mosdns-cdnctl update-lists --pin-remote HEAD --pin-source %s` (or %q)",
			err, rules.RepositoryV2Fly, rules.RepositoryChina)
		return exitStateUnavailable
	}

	// The DESTINATION is the primary source, and it is not a function of what this
	// machine happens to be published from. The fallback is not a second primary:
	// it is what this project falls back to when the primary cannot be reached, and
	// a machine still on it has not reached the primary yet. Resolving against the
	// published lock instead would ask the fallback where it had moved on and
	// republish the same smaller list every day, with the primary never fetched at
	// all -- which is the state this whole primary/fallback split exists to end.
	destination := rules.RepositoryChina
	// migrating is that transition: the machine is published from a source other
	// than the one it is being moved onto. It decides one thing below -- whether the
	// primary's size may be compared against what is on disk -- and it is decided
	// here, once, rather than inferred from two unequal numbers further down.
	migrating := found && pinned.Primary.Repository != destination
	// gaining is this machine published a dnsmasq primary with NO supplement beside
	// it -- what a first migration from the fallback leaves behind, and what a
	// manual `--pin-source` install of the primary leaves behind. It is the same
	// shape as migrating: the published pair holds nothing of the source, so there
	// is no previous contribution of it to compare a new one against.
	//
	// It is a separate name rather than an extra arm of `migrating` because the two
	// guards are skipped for different sources. A migration moves the PRIMARY, so
	// the primary's baseline is missing; a gaining machine is already on the
	// primary, so the SUPPLEMENT's baseline is the missing one, and the primary's
	// guardrail runs normally against a like-for-like count.
	gaining := pinned.Supplement == nil

	client := services.newHTTPClient()
	resolved, err := rules.ResolveHEAD(ctx, client, destination)
	if err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}
	// The archive is the same whatever entries are converted; what the operator's
	// switches change is which files of it become rules. Narrowing here -- after the
	// digest was computed over the whole archive -- is what keeps the lock's sha256 an
	// archive digest and its entries an honest record of the conversion.
	//
	// Before the download below, so the guardrail measures the list that would
	// actually be published: a run that converted three files and published two would
	// be sized against a list no machine would ever run.
	//
	// It cannot reach a v2fly primary -- `destination` is the dnsmasq repository on
	// every run, and a v2fly publication is the fallback, which names one entry rather
	// than a set -- so there is nothing here to narrow away.
	entries, err := chinaEntriesFrom(resolved.Primary.Entries, options.chinaEntries)
	if err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}
	resolved.Primary.Entries = entries
	// The supplement is resolved against ITS OWN repository and its own HEAD, for
	// the same reason the primary is resolved against the destination rather than
	// the lock's: a document cannot be looked up in a repository it does not live
	// in.
	supplement, err := resolveSupplement(ctx, client, pinned.Supplement)
	if err != nil {
		writeCLIError(stderr, "update-lists: the supplement could not be resolved, and publishing "+
			"the primary without it would drop the %d rules only it can express: %v",
			len(rules.SupplementKinds()), err)
		return exitStateUnavailable
	}
	// "Already at" means BOTH sources are where this machine left them, AND the
	// published pair was built from the entry set this run would convert.
	//
	// The entry set is the third clause because the first two answer a different
	// question than the one an operator asked. Both commits standing still means
	// upstream has not moved; it says nothing about the machine's own
	// configuration, which is the other half of what a daily refresh exists to
	// reconcile. A policy edit changes no commit id, so a predicate built only on
	// them reports "already at" on a machine whose operator just turned google off
	// -- and upstream commits rarely, so that switch would take weeks to show up
	// while every nightly run said it had nothing to do.
	//
	// The comparison is on the NARROWED set above, so it asks exactly the right
	// question: does what is published match what the operator's switches now ask
	// for. A lock that records the same files in a different order also differs
	// here, which republishes once and then settles -- the bytes are identical, so
	// the re-publication is a repair of the document rather than a change to the
	// list.
	//
	// `gaining` is what keeps this safe as well as honest. This build's refresh
	// always resolves a supplement beside a dnsmasq primary, so `supplement` is
	// never nil here and asking whether IT is nil says nothing about the machine.
	// The question is whether the PUBLISHED pair held one, and `pinned.Supplement`
	// is nil exactly then -- so the comparison below is the one that has a value to
	// dereference. Short-circuit order matters and is the whole safety property:
	// `!gaining` is tested before `pinned.Supplement.Commit` is read.
	//
	// The run must act rather than report already-at on a gaining machine, because
	// a source this machine has never published is not a source it is up to date
	// with. Its ~70 rules are simply absent from the published list -- the dnsmasq
	// syntax cannot express them -- and reporting a no-op would freeze the machine
	// on the short list for as long as the primary's own HEAD stays quiet.
	if !migrating && !gaining && found &&
		resolved.Primary.Commit == pinned.Primary.Commit &&
		supplement.Commit == pinned.Supplement.Commit &&
		slices.Equal(resolved.Primary.Entries, pinned.Primary.Entries) {
		// Already there. Nothing to do and nothing to say beyond the fact, because
		// re-downloading and re-publishing an identical commit is how a daily job
		// turns a no-op into wear on the disk the machine is running from.
		writeReportLine(stdout, "china-list: already at %s\n", pinned.Primary.Commit)
		return exitSuccess
	}

	candidate := rules.SourceLock{SchemaVersion: 2, Primary: resolved.Primary, Supplement: supplement}
	published, list, err := rules.Download(ctx, client, candidate)
	if err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}

	// Two guardrails, one per source. A primary compared against the whole published
	// list would be comparing 111k rules against whatever is on disk, and a supplement
	// compared against the primary would be comparing a 70-rule contribution against
	// the list it was merged into.
	//
	// The union cannot stand in for either, and the arithmetic says why. The
	// supplement is seventy rules beside the 110,551 this machine publishes, so a
	// supplement that lost every one of them moves the union by 0.063% and sails
	// through a 5% threshold; and a supplement that GAINED twenty rules can hide a
	// primary that fell from twenty to four, because the union grew. Comparing each
	// source with what this machine published for that same source is the only
	// comparison whose two sides mean the same thing.
	//
	// 110,551 is the measured figure rather than the 111,357 the design spec
	// quotes, and the gap between them is accounted for in
	// docs/measured-environment.md ("Where the spec's 111,357 / 111,287 came from
	// -- 806"). It does not move this argument: the ratio is 0.063% either way
	// against a 5% threshold, a factor of eighty.
	wasPrimary, wasSupplement := sourceRuleCounts(current, pinned.Supplement)
	isPrimary, isSupplement := sourceRuleCounts(list, supplement)
	if migrating {
		// The primary guardrail is SKIPPED here, and it is a branch rather than a
		// comparison against something else because there is nothing to compare
		// with: this machine has published no dnsmasq list at all, and the number on
		// disk is the FALLBACK's. Judging 110,551 dnsmasq rules against 8,363
		// v2fly rules is the cross-source comparison the whole guardrail is built
		// to refuse -- in the one direction that would refuse the intended
		// upgrade.
		//
		// The shrinking direction cannot hide in here either, and the reason is
		// structural rather than hopeful: the destination is never the fallback, so
		// the only list this can move FROM is the smaller one.
		//
		// It is said out loud because a guardrail that is skipped silently is
		// indistinguishable from one that passed, and this is the one run where an
		// operator cannot tell from the exit code alone whether anything was
		// checked.
		writeReportLine(stdout, "china-list: migrating from the %s list to the %s primary; the "+
			"collapse guardrail was skipped on this run, because it is judged per source and this "+
			"machine has published no %s list to compare against\n",
			pinned.Primary.Repository, rules.RepositoryChina, rules.RepositoryChina)
	} else if err := guardSize(stderr, "primary", &published.Primary, isPrimary, wasPrimary, minimumRetained); err != nil {
		return exitStateUnavailable
	}
	// The supplement is not optional for a dnsmasq primary, so this is a guardrail
	// and never a question about whether one exists. The `supplement != nil` test
	// that used to be here was unreachable: resolveSupplement always returns one,
	// and reading a reachable test as a live one is what let a nil published
	// supplement reach the comparison above.
	if gaining {
		// No previous supplement on this machine to weigh against, so the
		// guardrail cannot run at all -- and that is not a failure of the guard
		// skipping a real check, because there is no check to make. Said out loud
		// for the reason the migration says it: a guardrail that is skipped in
		// silence is indistinguishable from one that passed, and this is the run
		// that first puts ~70 rules into the list.
		writeReportLine(stdout, "china-list: adding the %s supplement for the first time; its collapse "+
			"guardrail was skipped on this run, because it is judged per source and this machine has "+
			"published no supplement to compare against\n", supplement.Repository)
	} else if err := guardSize(stderr, "supplement", supplement, isSupplement, wasSupplement, minimumRetained); err != nil {
		return exitStateUnavailable
	}

	// A configuration change and an upstream collapse look identical to a count, and
	// the guardrail above has just been passed by one of them. An operator turning a
	// switch off is a deliberate drop of a category of names; a source that lost
	// them is a fault nobody reviewed. The threshold is NOT relaxed for the first
	// and nothing is exempted -- 0.25%% is far above the 0.95 retention floor, so a
	// switched-off entry never trips it -- but the report has to say which of the two
	// the number was, because that is what decides the next action: an edit to
	// policy.yaml, or a look at upstream.
	//
	// Only when there WAS a previous publication from this source to change from. A
	// machine being migrated off the fallback has no dnsmasq entry set to compare
	// against: what `published` carries there is a v2fly ref, whose Entries is empty
	// by schema, so the set on the other side of this comparison would be the empty
	// set rather than one the operator chose. Saying the set changed here would
	// report a comparison that did not happen. This run already says one thing it
	// could not judge -- the primary guardrail it skipped -- and that is the
	// migration line above, which is about the guardrail and not about this.
	if found && !migrating && !sameEntrySet(pinned.Primary.Entries, published.Primary.Entries) {
		writeReportLine(stdout, "china-list: the entry set changed %s -> %s; the size guardrail "+
			"compared counts across that change, which is a configuration change and not an "+
			"upstream one\n", strings.Join(pinned.Primary.Entries, " "), strings.Join(published.Primary.Entries, " "))
	}

	// Publish what was MEASURED, not whatever HEAD has become since. This is the
	// whole reason the guard is not advisory: re-resolving here would mean the size
	// check applied to one commit and the publication applied to another, so upstream
	// moving during the run would publish an unmeasured list through the mechanism
	// built to prevent exactly that.
	//
	// The repository travels with the commit as a ref rather than a name, so
	// runPinRemote cannot resolve a measured commit against a constant and an
	// operator's --pin-source cannot redirect one.
	measured := options
	measured.pinRemote = published.Primary.Commit
	measured.primaryPin = &published.Primary
	measured.supplementPin = supplement
	return runPinRemote(ctx, measured, stdout, stderr, services)
}

// resolveSupplement returns the supplement a dnsmasq primary is published beside.
//
// It is wanted whenever the destination is the dnsmasq source, which is every time
// -- the dnsmasq syntax cannot express `full:` or `regexp:`, so a primary published
// alone is a list quietly missing the seventy-odd rules a supplement contributes.
// That makes two ordinary states need one RESOLVED rather than one carried: a
// cold start, and a machine published from the fallback, which by construction has
// no supplement because a v2fly primary may not carry one.
//
// A machine that already has one has it re-pinned in place, against the repository
// that issued it. The kinds come from the lock rather than from the package
// constant in that case: the lock is the document that says what went into the list
// a later reader is about to compare, and the allowlist in rules still gates the
// value. The slice is copied rather than aliased for the same reason rules exports
// it -- a lock sharing a package-level backing array could be rewritten through it.
func resolveSupplement(ctx context.Context, client *http.Client, current *rules.SourceRef) (*rules.SourceRef, error) {
	repository := rules.RepositoryV2Fly
	var kinds []string
	if current != nil {
		repository = current.Repository
		kinds = append([]string(nil), current.Kinds...)
	} else {
		kinds = append([]string(nil), rules.SupplementKinds()...)
	}
	resolved, err := rules.ResolveHEAD(ctx, client, repository)
	if err != nil {
		return nil, err
	}
	ref := resolved.Primary
	ref.Kinds = kinds
	return &ref, nil
}

// sourceRuleCounts splits a rendered list into the rules each of the two sources
// contributed, and returns the primary's first.
//
// The split is by the rule's own kind, which is what the lock records: a line whose
// prefix is one of the supplement's kinds came from the supplement, and every other
// line came from the primary. It needs no second download of the previous commit and
// no field added to the lock, and it is exact rather than estimated -- the two
// sources cannot produce the same line, since a `full:` rule is not a `domain:` one.
//
// Comments are not rules and are counted for neither. They come from the primary
// (it is the only converter that emits them) and they are upstream's prose about
// entries it turned off, so counting them would let a paragraph stand in for a rule
// that disappeared.
func sourceRuleCounts(list []byte, supplement *rules.SourceRef) (primaryRules, secondRules int) {
	fromSupplement := map[string]bool{}
	if supplement != nil {
		for _, kind := range supplement.Kinds {
			fromSupplement[kind] = true
		}
	}
	for _, line := range strings.Split(string(list), "\n") {
		text := strings.TrimSpace(line)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		kind, _, found := strings.Cut(text, ":")
		if found && fromSupplement[kind] {
			secondRules++
			continue
		}
		primaryRules++
	}
	return primaryRules, secondRules
}

// guardSize refuses one source whose rule count fell below the retained fraction of
// what this machine published for that source, and says which source it was.
//
// The remedy is named per source because the two are not the same operation. A
// collapsed primary is undone by pinning that commit, and the flag that does it is
// the one a reader would otherwise have to look up: a commit is meaningless without
// its repository, so a command naming the commit alone cannot run. A collapsed
// SUPPLEMENT has no such command -- nothing here pins a second source's commit -- so
// the honest advice is to read the diff and wait, and the refusal says so rather than
// naming a command that would not touch the thing that collapsed.
func guardSize(stderr io.Writer, name string, ref *rules.SourceRef, incoming, published int, minimum float64) error {
	if published <= 0 || float64(incoming) >= float64(published)*minimum {
		return nil
	}
	remedy := fmt.Sprintf("Read the diff, then publish that commit deliberately with "+
		"`mosdns-cdnctl update-lists --pin-remote %s --pin-source %s`.",
		ref.Commit, ref.Repository)
	if name != "primary" {
		remedy = fmt.Sprintf("Read the diff at %s@%s. No command here pins a commit of a second "+
			"source, so the next refresh takes that repository's own HEAD again: the decision is "+
			"whether to wait for its next commit, and nothing on this machine changes until then.",
			ref.Repository, ref.Commit)
	}
	writeCLIError(stderr,
		"update-lists: refusing the %s at %s: it has %s where this machine published %s -- "+
			"fewer rules than a curated list loses in one commit, which is a mistake upstream "+
			"made rather than a change anybody reviewed here. The other source is not weighed "+
			"against this one; each is measured against its own. Nothing was changed. %s",
		name, ref.Commit, ruleCount(incoming), ruleCount(published), remedy)
	return fmt.Errorf("the %s collapsed", name)
}

// publishPrimaryOrFallback is the cold-start decision: publish the reviewed
// PRIMARY if this machine can reach it, and the fallback if it cannot.
//
// The predicate is the reachability of the PRIMARY, not "a failure happened". A
// fresh install on a working network must get the 110,551-rule list and the
// supplement beside it; the v2fly list is what this project falls back TO, not
// what it starts on. Publishing the fallback to a reachable origin would be a
// silent, eight-fold downgrade that no exit code distinguishes from a healthy
// install -- and, before the migration rule in refreshChinaList, one the machine
// then followed forever.
//
// Both paths run refreshChinaList's own decision, so the cold start and every
// later refresh publish through one code path and cannot disagree about what the
// primary is. The split is made here, on the primary's own resolution, because that
// is the only place where "can this machine reach its source" is a fact rather
// than an assumption.
//
// The primary is asked the cheap way -- the commit alone, no archive -- because
// the question is whether it can be REACHED. A machine that can goes on to
// refreshChinaList, which fetches the archive it is about to verify, so nothing is
// fetched twice.
func publishPrimaryOrFallback(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	client := services.newHTTPClient()
	if _, err := rules.ResolveCommit(ctx, client, rules.RepositoryChina, ""); err != nil {
		writeCLIError(stderr, "update-lists: the %s primary could not be reached (%v), so this machine "+
			"gets the %s fallback instead.\n", rules.RepositoryChina, err, rules.RepositoryV2Fly)
		return publishFallback(ctx, options, stdout, stderr, services)
	}
	return refreshChinaList(ctx, options, stdout, stderr, services)
}

// publishFallback publishes the list this project falls back TO -- v2fly as the
// PRIMARY and no supplement, because a supplement beside a v2fly primary is a
// document untrue about how the list was built -- and only on a machine that has no
// China list at all and cannot reach the primary.
//
// "Only then" is the whole rule, and it is enforced by the one caller rather than
// by a condition in here. A machine with a good list keeps it through a failed
// refresh: the last good result is strictly better than this one, which is an
// eighth the size, and replacing it would turn an outage into a downgrade. A machine
// with nothing gets rules rather than a silent hole where every query goes abroad.
//
// It is also the ONLY publisher of a v2fly primary, and that is now structural
// rather than lucky. refreshChinaList's destination is always the dnsmasq source --
// a machine published from v2fly is treated as one that has not reached the primary
// yet -- so the refresh can never publish this source at all, and the arithmetic
// that used to make an 8,363-rule publication self-refusing against a 110,551-rule
// one is no longer what holds the property up. The single caller is.
//
// It does not take the control lock's archive step because there is nothing to
// archive: this branch runs only when nothing is published. It does take the lock
// itself, because Publish replaces two files by two renames and a concurrent pin
// must not interleave with this one.
func publishFallback(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	client := services.newHTTPClient()
	pinned, err := rules.ResolvePinned(ctx, client, rules.RepositoryV2Fly, "")
	if err != nil {
		writeCLIError(stderr, "update-lists: this machine has no China list, and the %s fallback "+
			"could not be reached either (%v). Run `mosdns-cdnctl update-lists --pin-remote HEAD "+
			"--pin-source %s` once this machine can reach github.com", rules.RepositoryV2Fly, err, rules.RepositoryChina)
		return exitStateUnavailable
	}
	published, list, err := rules.Download(ctx, client, pinned)
	if err != nil {
		writeCLIError(stderr, "update-lists: the fallback could not be fetched or converted: %v", err)
		return exitStateUnavailable
	}

	release, err := services.acquireLock(options.controlLock)
	if err != nil {
		if errors.Is(err, filelock.ErrLocked) {
			writeCLIError(stderr, "update-lists: %s: the control lock is held, not publishing the fallback", options.controlLock)
			return exitLockHeld
		}
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}
	defer func() { _ = release() }()

	if err := rules.Publish(options.sourceLock, options.listFile, published, list); err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}
	writeReportLine(stdout, "china-list: this machine had no China list and the %s primary could not be "+
		"reached, so the %s fallback was published at %s (%s). The next refresh migrates it to the "+
		"primary once the origin is reachable.\n",
		rules.RepositoryChina, rules.RepositoryV2Fly, published.Primary.Commit, ruleCount(countListRules(list, published.Supplement)))
	return exitSuccess
}

// carriedSupplement is the supplement an operator's pin publishes beside the
// primary it re-pins, and it is read the way the repository in runPinRemote is:
// from the lock file directly.
//
// ReadPublishedPair refuses two things, and they want opposite answers. A pair
// whose list_sha256 disagrees with the list beside it is the state this publisher
// creates by design -- Publish renames the list first and the lock second -- and it
// is exactly what --force and --pin-source both exist to publish over. The lock
// beside it parsed, so the supplement it names is knowable, and the pair being
// replaced DID carry one: reading the refusal as "there is nothing to carry"
// removes the seventy-odd rules only the dnsmasq syntax cannot express, silently,
// on the two paths an operator reaches for when the machine is already broken.
//
// A lock this build cannot PARSE is the other refusal, and there the answer really
// is no supplement: a v1 document has no such field, and a document that does not
// parse cannot describe one. That is said out loud rather than assumed, because a
// run that quietly drops a second source is indistinguishable from the bug above --
// but it is a note and not a refusal, because refusing here would strand the v1
// re-pin that --pin-source exists to make possible, which is the stranding this
// file has already been round for twice.
//
// The second answer is `nothingPublished`, and it is true in exactly one shape: there
// is no lock on disk, or the one there is is empty. It is a REPORTING fact and not a
// deciding one -- what decides is the other two answers together, a nil ref from a
// lock that did not fail to parse -- and it is the difference between "this machine
// had nothing published" and "the lock this machine ran named no second source",
// sentences of which only one is true at a time.
//
// An earlier version of this function turned it round and treated a FIRST INSTALL as
// the only state in which resolving a second source was right, on the reasoning that
// a machine which has published something should not be searched for a source it did
// not ask for. That reasoning is what left the defect this file carries. A first
// install published the primary alone, and the lock it wrote named no supplement --
// so the next re-pin read that lock, saw something published, carried nothing, and
// published the primary alone again. Silently, in a loop, for as long as the operator
// kept typing the command.
//
// refreshChinaList's `gaining` path does repair that state, and it was the reason the
// narrower reading looked safe: a machine with no supplement is one an unattended run
// will give one. But that path runs only under `--automatic`, and
// lists.china.automatic is OFF BY DEFAULT (internal/config/policy.go:46-54) because
// data/cn is curated by hand and accepting a commit to it unattended is a routing
// change nobody reviewed. On a default installation there is no unattended refresh to
// do it, so the only remedy a machine in that state has is the command that is being
// widened here.
//
// The note about an unreadable lock is NOT written here any more, because whether it
// matters is not known until the caller has decided what to publish: with a
// reachable second source the publication is about to carry a freshly resolved one,
// and a message saying it will name no supplement would then be false.
func carriedSupplement(options updateListOptions) (supplement *rules.SourceRef, nothingPublished bool, unreadable error) {
	published, _, found, err := rules.ReadPublishedPair(options.sourceLock, options.listFile)
	switch {
	case err == nil && found:
		return published.Supplement, false, nil
	case err == nil:
		// "Nothing is published" is an ANSWER from ReadPublishedPair rather than one
		// of its refusals -- a nil error with found=false -- so this, and not the read
		// below, is where an absent lock is recognised. Reading the same file again
		// would find it missing and say the same thing by accident, which is how the
		// first version of this function left a first install indistinguishable from a
		// machine whose lock it could not read.
		return nil, true, nil
	}
	raw, readErr := os.ReadFile(options.sourceLock)
	if readErr != nil || len(raw) == 0 {
		// No lock file at all, or an empty one. An empty file is not a document, so it
		// describes no machine state and is read the same way as an absent one. A pair
		// read can refuse with no lock file on disk -- a list published without one --
		// and this function's question is the same either way: there is no document to
		// carry a supplement from, and no document to report an unreadable one from.
		return nil, true, nil
	}
	lock, parseErr := rules.ParseSourceLock(raw)
	if parseErr != nil {
		return nil, false, parseErr
	}
	return lock.Supplement, false, nil
}

// pinSupplement is the supplement an operator's pin publishes beside the primary it
// resolved, and whether this run ACQUIRED one rather than carrying it.
//
// The carrying path is the older one and its reasoning is unchanged: a re-pin was
// asked about one source, so the second source travels at the commit this machine
// already runs, not at a new resolution. A publication that dropped it would remove
// every rule only it can express -- the same loss the refresh refuses to cause by
// accident, committed deliberately instead.
//
// What the carrying path could not answer is anything with NOTHING TO CARRY, which is
// not one state but two: a machine with nothing published at all, and a machine
// published from the dnsmasq primary whose lock names no supplement. Either way this
// command used to publish the dnsmasq primary ALONE, which is not a shorter version
// of the document the spec describes but a different one: the syntax that primary is
// written in cannot say a `full:` or a `regexp:` rule, so every rule only the second
// source can state is simply absent. Nothing detects that. The pair still describes
// itself, the list still converts, sorts and routes, and every gate in this command
// passes -- the loss is only visible as names that stop matching.
//
// The second of those two states is the one that does not heal. A first install is
// fixed the moment it is fixed, because the lock it writes names the supplement. A
// lock that names none is a loop: every later re-pin reads it, finds nothing to
// carry and publishes the primary alone again, which is how a machine that hit the
// defect kept hitting it. It is reachable without any of this having been released --
// `--pin-source felixonmars/dnsmasq-china-list` over a v1 lock publishes the primary
// alone the same way, and that is the recovery path this file's own refusals name --
// and nothing else repairs it on a machine that never turned the unattended China
// refresh on, because lists.china.automatic is off by default.
//
// So both states resolve a source, through resolveSupplement: the same function and
// the same reviewed-repository resolution refreshChinaList uses for exactly this
// state, because a machine with nothing to carry is one machine state reached by two
// commands. The ONE state that does not is a lock this build cannot PARSE, and it is
// excluded by name rather than by accident. A v1 document has no supplement field, so
// a lock that will not parse genuinely cannot describe a second source -- saying
// "this machine had none to carry" about a document whose contents are unknown would
// be a guess dressed as a reading. That case is left saying what it always said, out
// loud, and publishing what its operator asked for.
//
// A v2fly PRIMARY gets none, and that is not a special case bolted on: v2fly already
// carries every rule kind a supplement could contribute, so naming one beside it
// would make the lock a document untrue about how the list was built, and
// rules.validatePinnedSource refuses the pair. The fallback publication is therefore
// a dnsmasq-shaped document with one source, and the predicate here is the same one
// rules uses. It is the one guard against surprising an operator who has chosen
// v2fly deliberately: a machine deliberately on the fallback has no supplement to
// gain, and must not be given one by a rule that only ever adds.
//
// When the second source cannot be reached the primary is published anyway, and the
// gap is said on stderr. It is a note rather than a refusal for the reason
// carriedSupplement already gives: this command is the documented install, it
// cannot leave a machine worse than it found it, and refusing strands the operator on
// the one command documented as the way out. refreshChinaList's two guardrails refuse
// an unresolvable supplement and can, because that run has a published pair to keep.
//
// The note's last sentence is a PROMISE, and a promise this command makes has to be
// true: re-running the pin once the second source is reachable publishes the union.
// That was false for as long as the acquisition was gated on a first install, because
// the degraded run's own lock is the no-supplement state the re-run then declined to
// repair. There is no separate fix for it; it is what the widened predicate buys.
//
// The diagnostics are written HERE rather than by the caller, because whether the
// publication will carry a second source is not known until the fresh resolution has
// been attempted: carriedSupplement's "could not be read" is true whatever follows,
// but the fallback's "could not be resolved" is only true on one of two outcomes of
// the same call. A caller that printed either before asking would be guessing.
//
// The third answer is whether this machine had published anything at all. It changes
// no decision -- both states above resolve alike -- and it exists so that the report
// after a successful publication can say WHICH of them this was. "This machine had
// nothing published" is false of a machine that has been published for months, and an
// operator who typed a plain `--pin-remote HEAD` and was told their machine was
// empty has been told something untrue about their own machine.
func pinSupplement(ctx context.Context, client *http.Client, options updateListOptions, stderr io.Writer, primary *rules.SourceRef) (supplement *rules.SourceRef, acquired, nothingPublished bool) {
	// A measurement wins outright: refreshChinaList resolved, downloaded, converted
	// and sized this ref during this run and has already said everything there is to
	// say about a supplement this machine did not have.
	if options.supplementPin != nil {
		return options.supplementPin, false, false
	}
	carried, nothing, unreadable := carriedSupplement(options)
	if carried != nil {
		return carried, false, nothing
	}
	// A v2fly primary is the fallback publication and has no supplement, so the only
	// thing left to say is whether the lock this machine had could be read.
	if primary.Repository != rules.RepositoryV2Fly && unreadable == nil {
		resolved, err := resolveSupplement(ctx, client, nil)
		if err == nil {
			return resolved, true, nothing
		}
		// Degraded, and said. The primary is still published: see the doc comment for
		// why this is not a refusal. What that justification IS depends on the state,
		// because the first-install one is untrue of a machine that already has a
		// hundred and eleven thousand rules on disk -- it would tell an operator
		// holding a working list that it holds none.
		//
		// The widened justification is careful about what it claims. Refusing would not
		// change nothing on disk: this run is a PIN, so the operator asked for the
		// primary to move, and refusing would strand them on the commit they already
		// run. What is true is narrower and is what the sentence says -- the rules in
		// question are ALREADY missing from what this machine runs, so publishing
		// without them adds no new loss, and the only thing refusing buys is an
		// operator who cannot repair their pin by any command at all.
		publishedAnyway := "this machine has no China list at all and a whole list missing seventy rules is strictly better than none"
		if !nothing {
			publishedAnyway = "the lock this machine ran already named no second source, so those rules are " +
				"already missing from what it runs and refusing would strand the operator on the commit " +
				"they already run, by a command that is documented as the way out"
		}
		writeCLIError(stderr, "update-lists: the %s supplement could not be resolved, so this "+
			"publication names the %s primary and no supplement: %v\n"+
			"The rules only a second source can express are missing from the list this command "+
			"publishes, and nothing about that pair looks wrong from the outside: the list still "+
			"converts and still routes, it just stops matching names such as the CDN edge names "+
			"only that source carries. The primary is published anyway, because %s. Run "+
			"`mosdns-cdnctl update-lists --pin-remote HEAD` once this machine can reach %s, and the "+
			"run that succeeds publishes the union.",
			rules.RepositoryV2Fly, primary.Repository, err, publishedAnyway, rules.RepositoryV2Fly)
	}
	if unreadable != nil {
		// True whatever was decided above, which is why it is worded as what was
		// read rather than as what is published: the outgoing lock named a machine
		// state this build cannot account for, and no amount of what follows changes
		// that. It is a note and not a refusal for the reason above -- refusing
		// strands the v1 re-pin --pin-source exists to make possible.
		writeCLIError(stderr, "update-lists: the published source lock could not be read, so no "+
			"supplement could be carried over from it: %v\n"+
			"A list built from two sources carries the rules only the second one can express, and "+
			"nothing here can tell whether this machine was running one. Read the list this command "+
			"publishes, and re-pin with `--pin-source <repository>` if it is short.", unreadable)
	}
	return nil, false, nothing
}

// writeDownloadRemedy adds the way past a refusal to the message that names it, for
// the two failures a Download can refuse that leave the operator with no command.
//
// Everything else Download refuses is upstream's fault and self-explaining: a digest
// that does not match, a line the converter does not recognise, an archive larger than
// the envelope. Those are read, judged, and published again once somebody has looked.
// These two are not, because they end the run rather than the document:
//
//   - The supplement cannot travel beside a fallback primary. The operator asked for
//     the fallback by name, the machine already publishes a supplement, and the two
//     cannot be in one lock -- so nothing is published and the published pair is still
//     the one the machine is running. Without the remedy below, the only route is a
//     hand edit under /var/lib/mosdns/lists, which is the outcome this command's other
//     refusals exist to prevent.
//   - The supplement resolved but converted to nothing, which is a different failure
//     from resolution and was not covered by the "note, not refusal" reasoning: the
//     source WAS reached, so that contract does not apply, and a first install exits 3
//     with nothing published. The source changed -- upstream moved the rules -- and the
//     pin this machine was on is still on disk and still running, which is the thing to
//     roll back to.
func writeDownloadRemedy(stderr io.Writer, options updateListOptions, err error) {
	switch {
	case errors.Is(err, rules.ErrSupplementBesideFallback):
		writeCLIError(stderr, "Nothing was published, and %s is still the pair this machine "+
			"runs. The supplement it names cannot travel beside a %s primary, so the way past "+
			"this is to remove the `supplement` field from that lock and run the same command "+
			"again.",
			options.sourceLock, rules.RepositoryV2Fly)
	case errors.Is(err, rules.ErrSupplementContributedNothing):
		writeCLIError(stderr, "The source changed upstream: %s resolved to nothing of the kinds "+
			"the lock records, and this install has published nothing. The pin in %s is "+
			"untouched and is still what this machine runs, so the thing to roll back to is the "+
			"one already there -- pin a commit you have read the diff of, or leave it until "+
			"upstream restores those rules.", rules.RepositoryV2Fly, options.sourceLock)
	}
}

func runPinRemote(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	// Read before anything is resolved, downloaded or written, so a machine that
	// cannot say which entries it converts has published nothing at all when it finds
	// out. The unattended path has already read the policy and carries the set on the
	// options; this is the hand-run path, and it is the reason the read cannot be
	// optional.
	//
	// What the alternative would be is worth stating plainly, because it is the
	// tempting one: fall back to the reviewed set when the policy cannot be read. A
	// pin that guessed would exit 0, write a lock, and convert a list -- and an
	// operator who had switched google off would get google's names back with no
	// message anywhere. A refusal is the only answer that cannot be mistaken for a
	// successful pin.
	if options.chinaEntries == nil {
		entries, err := chinaEntriesFromPolicy(services, options)
		if err != nil {
			writeCLIError(stderr, "%v", err)
			return exitInvalidCLI
		}
		options.chinaEntries = entries
	}
	client := services.newHTTPClient()
	// Which repository the commit is resolved against, in the order the three ways
	// of naming one are trusted.
	//
	// A primaryPin is what a MEASUREMENT produced: refreshChinaList hands over the
	// ref it downloaded, verified and converted, and the repository that ref lives
	// in. It is first and nothing overrides it, because the commit that is about to
	// be published is the one the guardrail just measured, and asking any other
	// repository for it would verify a digest against an archive the commit is not
	// in -- or worse, find a commit that happens to exist there and publish it
	// under a lock naming a source nobody measured.
	//
	// That is also why --pin-source cannot reach past it. The parser already stops
	// an unattended run from carrying the flag at all, so the ordering below is not
	// redundant: it is the rule, stated where the resolution happens.
	repository := ""
	if options.primaryPin != nil {
		repository = options.primaryPin.Repository
	}
	if repository == "" && options.pinSource != "" {
		// An operator's --pin-source is the one pin that does not consult the
		// published lock, and it has to come before that lock is read: a lock this
		// build refuses -- a schema version 1 document -- cannot say which
		// repository to pin, and reading it is the refusal the --pin-source
		// operator is here to get past.
		repository = options.pinSource
	}
	if repository == "" {
		// Nothing named one, so the published lock does.
		published, _, found, readErr := rules.ReadPublishedPair(options.sourceLock, options.listFile)
		if readErr != nil && rules.PublishedPairRefuses(readErr) && options.force {
			// A pair that disagrees with itself still NAMES a repository -- the
			// lock beside it parsed, and its primary is right there. It is the LIST
			// that does not match, so the repository is known and only the pair is
			// broken. ReadPublishedPair returns a zero lock on any error, so the
			// lock is read directly rather than recovered from its refusal.
			//
			// Refusing to read it here would leave --force with no way to run: this
			// read is where the repository comes from, and stranding the operator a
			// second time is the defect this whole flag exists to fix.
			if raw, readLockErr := os.ReadFile(options.sourceLock); readLockErr == nil {
				if lock, parseErr := rules.ParseSourceLock(raw); parseErr == nil {
					published = lock
					found = true
					readErr = nil
				}
			}
		}
		if readErr != nil {
			// There is no repository to pin without the lock, so this refusal has
			// to say which flag supplies one. A refusal that names no way forward
			// leaves the operator to edit a file by hand, which is the outcome the
			// v1 lock's own refusal names this command to avoid.
			//
			// A pair that DISAGREES is a different state and needs a different
			// answer: the lock beside it parsed, so the repository is known and
			// only the pair is broken -- which is what a crash between the two
			// renames leaves, and --force is what publishes over it. Naming
			// --pin-source here would send the operator down a path that cannot
			// work, because the pin would still refuse the disagreement below.
			if rules.PublishedPairRefuses(readErr) {
				writeCLIError(stderr, "update-lists: %v.\n"+
					"This is the state a crash between this command's two renames leaves behind, and no "+
					"hand edit is needed to reach it: the list was renamed into place and the lock was not.\n"+
					"Nothing was published, and the pair on disk is exactly as you found it.\n"+
					"Publish a fresh pair with `--pin-remote HEAD --force`, which replaces both files "+
					"together and leaves a pair that describes itself.",
					readErr)
				return exitStateUnavailable
			}
			writeCLIError(stderr, "update-lists: %v. Name the source to pin with `--pin-source %s` "+
				"(or %q) to pin without reading the published lock", readErr, rules.RepositoryV2Fly, rules.RepositoryChina)
			return exitStateUnavailable
		}
		if found {
			// The published lock outranks the default. A machine that asked for a
			// source by name got a lock saying so, and a later unqualified pin
			// re-pins THAT source -- otherwise the first-install default below
			// would quietly drag a deliberate choice onto whatever it happens to
			// name, which is the same silent substitution the default is not
			// allowed to make in the other direction.
			repository = published.Primary.Repository
		} else {
			// Nothing published yet is a first install, and nothing on this
			// machine says which source to install -- so the reviewed PRIMARY is
			// the whole answer rather than a guess.
			//
			// It is the primary and not the fallback because v2fly is no longer the
			// primary but is kept as the fallback. Before this change there was one
			// source and `--pin-remote HEAD` was unambiguous; with two, defaulting
			// to the demoted one would mean an operator who typed it got v2fly
			// rather than the China list they asked for, while the automatic cold
			// start installed the primary on the very same machine. `--pin-source`
			// is how an operator asks for the fallback deliberately, and it works
			// here unchanged.
			repository = rules.RepositoryChina
		}
	}
	// No option means HEAD, and HEAD means the repository's current default-branch
	// commit. A 40-character commit means that commit, which is how a pin accepted by
	// mistake is undone: the rollback has to be able to name where it is going back
	// to, and "whatever upstream says now" is not an answer to that question.
	//
	// A measured pin is used as it stands. refreshChinaList measured it, which means
	// the rules.Download that sized it fetched this archive and verified this digest
	// during this run; resolving it again would re-fetch the same archive to compute
	// the same number. The condition is the commit the caller measured, so a pin
	// naming any other commit still goes the long way round and is verified here.
	var resolved rules.SourceLock
	if options.primaryPin != nil && options.primaryPin.Commit == options.pinRemote {
		resolved = rules.SourceLock{SchemaVersion: 2, Primary: *options.primaryPin}
	} else {
		pinnedRepository, resolveErr := rules.ResolvePinned(ctx, client, repository, options.pinRemote)
		if resolveErr != nil {
			writeCLIError(stderr, "update-lists: %v", resolveErr)
			return exitStateUnavailable
		}
		resolved = pinnedRepository
	}
	// The same narrowing the refresh does, on whichever of the two ways above produced
	// the lock: the measured fast path hands over a ref that was already narrowed, and
	// this leaves it alone because narrowing a narrowed set is a fixed point, while
	// the long way round hands over the reviewed set and this is what trims it.
	//
	// After the resolution rather than inside it, because the resolution's job is to
	// say what upstream publishes -- which is the whole archive -- and the operator's
	// switches say which files of it become rules. A v2fly primary is left as it is:
	// it names one entry rather than a set, and the switches are not about it.
	if resolved.Primary.Repository == rules.RepositoryChina {
		entries, err := chinaEntriesFrom(resolved.Primary.Entries, options.chinaEntries)
		if err != nil {
			writeCLIError(stderr, "update-lists: %v", err)
			return exitStateUnavailable
		}
		resolved.Primary.Entries = entries
	}
	// The supplement travels with the primary unless the caller measured a new one.
	// An operator's pin re-pins the PRIMARY, and a publication that dropped the
	// second source would quietly remove every rule only it can express -- the same
	// loss the refresh refuses to make by accident, committed deliberately instead.
	// The commit carried over is the one already published, not a new resolution:
	// this command was asked about one source.
	//
	// The one exception is a run with NOTHING to carry -- no lock at all, or a lock
	// naming no second source -- which used to publish the primary alone. `acquired`
	// records that the second source was RESOLVED rather than carried, and
	// `nothingPublished` which of the two empty states this was, so the report can
	// say so: a run that quietly acquires a second source and a run that quietly
	// drops one are the same run seen from outside, and so are two runs that acquire
	// one for reasons an operator cannot tell apart.
	supplement, acquired, nothingPublished := pinSupplement(ctx, client, options, stderr, &resolved.Primary)
	pinned, list, err := rules.Download(ctx, client, rules.SourceLock{
		SchemaVersion: 2,
		Primary:       resolved.Primary,
		Supplement:    supplement,
	})
	if err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		writeDownloadRemedy(stderr, options, err)
		return exitStateUnavailable
	}

	release, err := services.acquireLock(options.controlLock)
	if err != nil {
		if errors.Is(err, filelock.ErrLocked) {
			writeCLIError(stderr, "update-lists: %s: the control lock is held, not publishing %s", options.controlLock, resolved.Primary.Commit)
			return exitLockHeld
		}
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}
	defer func() { _ = release() }()

	// The outgoing pair is read, and the two ways it can be unsatisfiable are
	// different problems with different answers.
	//
	// A lock this build cannot PARSE is the case --pin-source exists for: the
	// pair says nothing about which repository to pin, the operator has named
	// one, and the publication replaces a document this build was never able to
	// read. It goes to stderr and continues -- there is no disagreement to
	// preserve, because a document that does not parse cannot disagree with
	// anything.
	//
	// A pair that PARSES and disagrees with itself is the opposite, and the most
	// important thing to say about it is that NOBODY has to have edited anything.
	// Publish cannot rename the two files as one operation, so it publishes the
	// list first and the lock second, and a crash between those renames leaves
	// the previous lock beside a new list -- a state this project creates by
	// design, which Publish's own doc comment states. An earlier version of this
	// comment claimed the only way here was a hand edit, which was false, and
	// the refusal built on it turned a transient state the publisher produces
	// into a permanent one.
	//
	// So it is refused by default, and --force publishes over it. The refusal
	// earns that default: nothing here archives cn-domains.txt, so publishing
	// over the list destroys the only trace of what was on disk, and a line on
	// stderr is the whole record. The flag is the whole answer to that, and it
	// waives nothing else -- the collapse guardrail, the allowlist and the
	// archive ordering are all upstream of this and none of them consults it.
	if _, _, _, err := rules.ReadPublishedPair(options.sourceLock, options.listFile); err != nil {
		switch {
		case rules.PublishedPairRefuses(err) && !options.force:
			writeCLIError(stderr, "update-lists: %v.\n"+
				"This is the state a crash between this command's two renames leaves behind, and no "+
				"hand edit is needed to reach it: the list was renamed into place and the lock was not. "+
				"Nothing was published, and the pair on disk is exactly as you found it.\n"+
				"Publish a fresh pair with `--pin-remote HEAD --force`, which replaces both files "+
				"together and leaves a pair that describes itself. If you have no route out, restore "+
				"the list from the lock instead: its digest is the list_sha256 the refusal above prints.",
				err)
			return exitStateUnavailable
		case rules.PublishedPairRefuses(err):
			// Forced, and said so: the operator replaced a list whose previous
			// contents are in no archive, and that is worth a line in the record.
			writeCLIError(stderr, "update-lists: --force: publishing over a pair that disagrees with "+
				"itself. The list being replaced is archived nowhere, so %s is the last copy of it.",
				options.listFile)
		default:
			writeCLIError(stderr, "update-lists: replacing a published lock this build cannot read: %v", err)
		}
	}
	// Archived before the publish and replaced by it, and the order is the mechanism:
	// once the new lock is renamed into place the old one no longer exists anywhere,
	// so an archive taken afterwards records the commit that was just accepted rather
	// than the one this machine was on. Taken before, a publish that fails leaves an
	// archive naming a commit that really was current -- the one an operator
	// recovering from a failed unattended refresh needs.
	//
	// A failure here stops the pin rather than being warned about. Publishing without
	// an archive is the one outcome this cannot be recovered from: the rollback target
	// is destroyed by the very operation that needed it.
	//
	// The canonical archiver is tried FIRST and the verbatim one is a fallback for
	// the ONE failure that is about the document rather than the archive: a lock
	// this build cannot parse. Choosing on whether the outgoing lock parses
	// rather than on which flag was typed is what keeps a healthy machine's
	// archive re-encoded -- the property Archive exists to preserve, and one that
	// a --pin-source run has no reason to give up.
	//
	// The fallback is deliberately narrow. A disk that is full, a directory that
	// will not sync, a path that is both the archive and the lock: those are
	// failures of the archive, and answering them by copying the bytes would
	// report an archive that is not there.
	if err := rules.Archive(options.previousLock, options.sourceLock); err != nil {
		if !errors.Is(err, rules.ErrLockUnreadable) {
			writeCLIError(stderr, "update-lists: archive the outgoing pin, so publishing would leave "+
				"no way back: %v", err)
			return exitStateUnavailable
		}
		if verbatimErr := rules.ArchiveVerbatim(options.previousLock, options.sourceLock); verbatimErr != nil {
			writeCLIError(stderr, "update-lists: archive the outgoing pin, so publishing would leave "+
				"no way back: %v", verbatimErr)
			return exitStateUnavailable
		}
	}
	if err := rules.Publish(options.sourceLock, options.listFile, pinned, list); err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}

	if acquired {
		// Said after Publish rather than before, so the run claims an acquisition
		// only for a publication that happened. It names the repository and the
		// commit because a report saying "a second source was added" without either
		// is a report an operator cannot check anything against.
		//
		// The clause naming WHY is not decoration. Both empty states resolve a
		// supplement alike, so the one thing that distinguishes them in the report
		// is which one this was -- and "this machine had nothing published" is
		// plainly untrue of a machine that has been published for months.
		carriedFrom := "this machine had nothing published"
		if !nothingPublished {
			carriedFrom = "the lock this machine ran named no second source"
		}
		writeReportLine(stdout, "china-list: added the %s supplement at %s; %s, and the %s primary "+
			"cannot express the %s rules only the second source contributes, so the published list "+
			"is the union of both sources\n",
			supplement.Repository, supplement.Commit, carriedFrom, pinned.Primary.Repository,
			strings.Join(supplement.Kinds, " and "))
	}
	writeReportLine(stdout, "pinned-commit: %s\n", pinned.Primary.Commit)
	writeReportLine(stdout, "pinned-archive-sha256: %s\n", pinned.Primary.SHA256)
	writeReportLine(stdout, "pinned-list-sha256: %s\n", pinned.ListSHA256)
	writeReportLine(stdout, "pinned-rules: %d\n", countListRules(list, pinned.Supplement))
	writeReportLine(stdout, "published-source-lock: %s\n", options.sourceLock)
	writeReportLine(stdout, "archived-previous-source-lock: %s\n", options.previousLock)
	writeReportLine(stdout, "published-list: %s\n", options.listFile)
	return exitSuccess
}

// runRefreshRanges publishes the response rewriter's prefix list, and nothing
// else. It is the mode a package installation runs before the router starts,
// because the rewriter refuses to construct without that list and the only
// producer it had was a measurement run that spends the day's bandwidth budget.
//
// What it does not do is the part that makes it safe to run at install time. It
// builds no prober, opens no socket to a candidate address, and never constructs
// an optimizer Runner, so there is no measurement and no budget charge: a fresh
// installation cannot starve the first nightly with a file it needs before the
// nightly exists. The single HTTP request it makes is the range document itself,
// and the two files it writes -- the cache envelope and the prefix list beside it
// -- are both rendered from that one in-memory document, so they cannot describe
// different days. internal/candidate holds that: Refresh is the fetch half of
// Candidates with the sampling removed, sharing the read and the publication.
//
// It takes no control lock. The two files are each replaced by a same-directory
// temporary and a rename, so a reader never sees half of one, and a lock held
// across a network request would keep the router's own control operations out
// while an origin is slow. It also touches nothing the China list owns: a
// separate mode rather than a flag is what keeps an install from re-pinning that
// list, which ruling 59 forbids.
//
// The snapshot the package ships is the fourth thing this mode consults, and it
// is the last: the origin, then the document this machine published before, then
// the pair `/usr/share/mosdns-router` carries. That order is the China list's, and
// it is why a `dpkg` upgrade on an offline machine keeps the ranges its selector
// was built against while a fresh one gets a working install instead of a
// refusal. A snapshot that does not verify is not published and is not warned
// about: it is a refusal, because the only alternative is a selector over ranges
// this project cannot account for.
func runRefreshRanges(ctx context.Context, options updateListOptions, stdout, stderr io.Writer, services services) int {
	source, err := candidate.NewCloudflareSourceWithPin(
		services.newHTTPClient(), options.rangesURL, options.rangesCache,
		candidate.PinnedSnapshotPaths{Snapshot: options.pinnedRanges, Lock: options.pinnedRangesLock},
	)
	if err != nil {
		writeCLIError(stderr, "update-lists: %v", err)
		return exitInvalidCLI
	}
	refreshed, err := source.Refresh(ctx)
	if err != nil {
		// Nothing is reported on failure, because nothing was published: a report
		// naming a file that is not there is how an installer concludes it has the
		// prefix list when the router will refuse to start without it.
		writeCLIError(stderr, "update-lists: %v", err)
		return exitStateUnavailable
	}
	writeReportLine(stdout, "ranges-url: %s\n", refreshed.URL)
	writeReportLine(stdout, "ranges-etag: %s\n", refreshed.ETag)
	writeReportLine(stdout, "ranges-prefixes: %d\n", refreshed.Prefixes)
	// The stale flag is what tells an operator the ranges are the last ones this
	// build accepted rather than the ones the origin publishes today, and a
	// router that starts on a stale list is a router classifying against
	// yesterday's space.
	writeReportLine(stdout, "ranges-stale: %t\n", refreshed.Stale)
	// Which of the three documents answered, because "stale" alone cannot tell a
	// machine three days old from a machine that has been installing from the same
	// package copy for a year. The two are different states with different
	// remedies: one is a timer that has not run, the other is a package whose pin
	// nobody has refreshed.
	writeReportLine(stdout, "ranges-source: %s\n", documentSource(refreshed))
	if refreshed.Pinned {
		reportPin(stdout, refreshed.Pin, services.now())
	}
	writeReportLine(stdout, "published-ranges-cache: %s\n", refreshed.CachePath)
	writeReportLine(stdout, "published-prefix-list: %s\n", refreshed.PrefixPath)
	return exitSuccess
}

// documentSource names which of the three places a published document came from.
func documentSource(refreshed candidate.RangeRefresh) string {
	switch {
	case refreshed.Pinned:
		return "pinned-snapshot"
	case refreshed.Stale:
		return "cache"
	default:
		return "origin"
	}
}

// reportPin states what a package's shipped snapshot holds and how old it is.
//
// The age is the whole reason this function exists. A three-month-old pin is a
// perfectly good input for a selector, and a pin nobody measures the age of is
// not: it is the difference between a stale artefact an operator can decide
// about and a stale artefact that is simply how the machine has always been. It
// is computed from the command's own clock rather than a wall clock read here, so
// every timestamp in one report is one reading.
func reportPin(output io.Writer, pin candidate.PinnedSnapshot, now time.Time) {
	writeReportLine(output, "ranges-pinned-snapshot: %s\n", pin.SnapshotPath)
	writeReportLine(output, "ranges-pinned-lock: %s\n", pin.LockPath)
	writeReportLine(output, "ranges-pinned-sha256: %s\n", pin.SHA256)
	writeReportLine(output, "ranges-pinned-revision: %s\n", pin.Revision)
	writeReportLine(output, "ranges-pinned-at: %s\n", pin.FetchedAt.UTC().Format(time.RFC3339))
	writeReportLine(output, "ranges-pinned-age: %s\n", pinAge(now, pin.FetchedAt))
	writeReportLine(output, "ranges-pinned-prefixes: %d\n", pin.Prefixes)
	writeReportLine(output, "ranges-pinned-prefix-list-sha256: %s\n", pin.PrefixListSHA256)
}

// pinAge is how long ago a pin was taken, and never negative: a pin whose
// recorded time is in the future is a lock with a wrong date in it, and reporting
// a negative age would be a way of saying so that reads like a measurement. The
// zero is the whole answer instead, and the date beside it is what an operator
// has to look at.
func pinAge(now, taken time.Time) time.Duration {
	if age := now.Sub(taken); age > 0 {
		return age
	}
	return 0
}

// countListRules counts the rules a published list added to the router's China set.
//
// It delegates to sourceRuleCounts rather than counting lines, and that is the whole
// difference: a rendered list is not all rules. renderList writes the dnsmasq
// converter's disabled-upstream reasons as a comment block above them and a blank line
// between, and a line count scores those as rules. On the shipped pair that is 6
// comments and 1 separator -- so the figure printed was 110,558 for a list the lock
// and the matcher both call 110,551, and every reader comparing the two had to work
// out the seven.
//
// sourceRuleCounts is the function the guardrails measure with, so a report of how
// many rules a publication added is the same number the refusal that withheld the
// publication would have quoted. Two functions counting the same thing two ways is
// how a report ends up contradicting the thing it is reporting about.
func countListRules(list []byte, supplement *rules.SourceRef) int {
	primary, second := sourceRuleCounts(list, supplement)
	return primary + second
}

// sourceRuleCounts is what this delegates to, and its skip rule is the property that
// matters here: it drops a line that is empty or begins with '#', which is what a
// comment block and renderList's separator both are. The dependency is named because it
// is the whole reason the two counts below can be compared at all.

// writeReportLine appends one line of a report.
func writeReportLine(output io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(output, format, args...)
}

// writeReport hands a complete report to the caller's output.
func writeReport(stdout, stderr io.Writer, report []byte) int {
	if _, err := stdout.Write(report); err != nil {
		writeCLIError(stderr, "update-lists: write report: %v", err)
		return exitStateUnavailable
	}
	return exitSuccess
}
