package goselfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultGitHubAPI is the API root used when GitHubSource.APIBase is empty.
// Point APIBase at a GitHub Enterprise installation's /api/v3 root to update
// from one.
const DefaultGitHubAPI = "https://api.github.com"

// maxResponseSize bounds every response read into memory. Release archives are
// tens of megabytes; this is large enough for any plausible one and small
// enough that a hostile or misconfigured endpoint cannot exhaust memory.
const maxResponseSize = 512 << 20

// GitHubSource reads releases from GitHub's REST API.
type GitHubSource struct {
	// Owner and Repo identify the repository.
	Owner string
	Repo  string

	// Token authenticates requests. Leave it empty and the source resolves one
	// itself: $GITHUB_TOKEN, then $GH_TOKEN, then TokenFunc, then
	// $GITHUB_TOKEN_COMMAND — which defaults to `gh auth token`.
	//
	// Without any credential GitHub permits 60 requests per hour per IP address,
	// shared with every other anonymous caller behind the same egress, and
	// denies private repositories.
	Token string

	// TokenFunc is a source of the caller's own, tried after the environment and
	// before the command. Returning "" falls through.
	//
	// gh is the default, so this is for a credential neither the environment nor
	// a command can produce.
	//
	// Called only when a request is about to be made, because a credential can
	// be expensive to obtain and [autoupdate]'s gate declines most invocations
	// without touching the network.
	TokenFunc func() string

	// resolved caches the credential for this source's lifetime. A check that
	// also fetches a changelog makes several requests, and the command behind
	// this can be a vault unlock.
	resolveOnce  sync.Once
	resolved     string
	resolvedFrom tokenOrigin

	// HTTPClient performs requests. Defaults to http.DefaultClient.
	HTTPClient *http.Client

	// APIBase overrides [DefaultGitHubAPI].
	APIBase string

	// AllowPrerelease returns the highest version even if it is marked as a
	// prerelease. GitHub's "latest release" endpoint excludes them, so this
	// reads the release list instead.
	AllowPrerelease bool

	// TagPrefix selects one release stream in a repository that publishes
	// several, as in "cli/" for tags of the form cli/v1.2.3. Empty means the
	// repository publishes a single stream tagged v1.2.3, which is the common
	// case and the default.
	//
	// A prefix is not cosmetic: Go requires a module in a subdirectory to be
	// tagged with that subdirectory, and GitHub's "latest release" endpoint is
	// repository-wide, so it will happily return another component's release.
	// Setting this switches to the release list and filters it, which is the
	// only way to ask for the newest release of one stream.
	//
	// Reported tags have the prefix removed, so [Release.Tag] is a version as
	// documented and callers never see the repository's tag layout.
	TagPrefix string
}

type githubRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
		// The API asset endpoint, not browser_download_url. The latter is a
		// github.com link that ignores an Authorization header, so a private
		// repository answers it with 404 however good the token is. The API
		// URL authenticates and redirects to the same bytes, and works
		// unauthenticated on a public repository, so it is right for both.
		URL  string `json:"url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

func (r githubRelease) toRelease(tagPrefix string) Release {
	assets := make([]Asset, 0, len(r.Assets))
	for _, a := range r.Assets {
		assets = append(assets, Asset{Name: a.Name, URL: a.URL, Size: a.Size})
	}
	return Release{
		Tag:        strings.TrimPrefix(r.TagName, tagPrefix),
		Assets:     assets,
		Prerelease: r.Prerelease,
	}
}

// LatestRelease implements [Source].
func (s *GitHubSource) LatestRelease(ctx context.Context) (Release, error) {
	if s.TagPrefix != "" || s.AllowPrerelease {
		return s.highestListedRelease(ctx)
	}

	var release githubRelease
	if err := s.getReleaseJSON(ctx, s.url("releases/latest"), &release); err != nil {
		return Release{}, err
	}
	if release.TagName == "" {
		return Release{}, fmt.Errorf("%w for %s/%s", ErrNoRelease, s.Owner, s.Repo)
	}
	return release.toRelease(""), nil
}

// highestListedRelease returns the highest-versioned release in the release
// list. It considers the tags carrying TagPrefix, which is every tag when the
// prefix is empty, and prereleases only when AllowPrerelease is set.
//
// It selects by version rather than by position. Within one stream those can
// disagree — a patch to an older line (cli/v1.4.1) published after a newer
// minor (cli/v1.5.0) sits earlier in a list GitHub orders by creation date —
// and offering that as an "update" would move the caller backwards.
//
// The list interleaves every stream in the repository, so the component being
// asked about may sit pages behind another one. The walk reads pages at the
// API maximum until a page holds a release in the stream or the list ends.
// It reads at most maxReleasePages. A walk stopped by that bound returns
// [ErrReleaseSearchIncomplete], so a search that read only part of the list
// never reads as [ErrNoRelease].
func (s *GitHubSource) highestListedRelease(ctx context.Context) (Release, error) {
	var best Release
	for page := 1; page <= maxReleasePages; page++ {
		var releases []githubRelease
		url := s.url(fmt.Sprintf("releases?per_page=%d&page=%d", releasesPerPage, page))
		if err := s.getReleaseJSON(ctx, url, &releases); err != nil {
			return Release{}, err
		}
		for _, release := range releases {
			candidate, ok := s.listedCandidate(release)
			if !ok {
				continue
			}
			if best.Tag == "" || compareVersion(canonical(candidate.Tag), canonical(best.Tag)) > 0 {
				best = candidate
			}
		}
		if best.Tag != "" {
			return best, nil
		}
		if len(releases) < releasesPerPage {
			return Release{}, s.noListedRelease()
		}
	}
	return Release{}, fmt.Errorf("%w: read %d releases of %s/%s and found none with tag prefix %q",
		ErrReleaseSearchIncomplete, maxReleasePages*releasesPerPage, s.Owner, s.Repo, s.TagPrefix)
}

// releasesPerPage is the API's maximum page size for the release list.
const releasesPerPage = 100

// maxReleasePages bounds the walk through the release list at 1,000 releases.
const maxReleasePages = 10

// listedCandidate reports whether a listed release belongs to the stream and is
// a usable version, and returns it with the prefix removed.
func (s *GitHubSource) listedCandidate(release githubRelease) (Release, bool) {
	if release.Draft || release.TagName == "" {
		return Release{}, false
	}
	if release.Prerelease && !s.AllowPrerelease {
		return Release{}, false
	}
	if !strings.HasPrefix(release.TagName, s.TagPrefix) {
		return Release{}, false
	}
	candidate := release.toRelease(s.TagPrefix)
	if !isValidVersion(canonical(candidate.Tag)) {
		return Release{}, false
	}
	return candidate, true
}

func (s *GitHubSource) noListedRelease() error {
	if s.TagPrefix != "" {
		return fmt.Errorf("%w for %s/%s with tag prefix %q", ErrNoRelease, s.Owner, s.Repo, s.TagPrefix)
	}
	return fmt.Errorf("%w for %s/%s", ErrNoRelease, s.Owner, s.Repo)
}

// Download implements [Source].
// The asset endpoint serves metadata by default and the file itself only when
// asked for bytes, so this Accept is what makes a download a download.
func (s *GitHubSource) Download(ctx context.Context, asset Asset) ([]byte, error) {
	return s.fetch(ctx, asset.URL, "application/octet-stream")
}

// Changelog implements [Changeloger], returning the subject line of every
// commit between two tags.
func (s *GitHubSource) Changelog(ctx context.Context, fromTag, toTag string) ([]string, error) {
	var payload struct {
		Commits []struct {
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		} `json:"commits"`
	}
	err := s.getJSON(ctx, s.compareURL(fromTag, toTag), &payload)

	// [Result.From] and [Result.To] always carry a "v", and a repository that
	// tags 1.2.3 has no ref by that name. So a 404 is asked once more without it.
	bareFrom, bareTo := strings.TrimPrefix(fromTag, "v"), strings.TrimPrefix(toTag, "v")
	var notFound *notFoundError
	if errors.As(err, &notFound) && (bareFrom != fromTag || bareTo != toTag) {
		err = s.getJSON(ctx, s.compareURL(bareFrom, bareTo), &payload)
	}
	if err != nil {
		return nil, err
	}

	subjects := make([]string, 0, len(payload.Commits))
	for _, entry := range payload.Commits {
		subject, _, _ := strings.Cut(entry.Commit.Message, "\n")
		if subject != "" {
			subjects = append(subjects, subject)
		}
	}
	return subjects, nil
}

// compareURL compares two versions as git refs. [Release.Tag] has TagPrefix
// stripped, and the refs that exist in the repository are the prefixed ones, so
// the prefix goes back on.
func (s *GitHubSource) compareURL(from, to string) string {
	return s.url("compare/" + s.TagPrefix + from + "..." + s.TagPrefix + to)
}

func (s *GitHubSource) url(path string) string {
	base := s.APIBase
	if base == "" {
		base = DefaultGitHubAPI
	}
	return fmt.Sprintf("%s/repos/%s/%s/%s", strings.TrimSuffix(base, "/"), s.Owner, s.Repo, path)
}

func (s *GitHubSource) getJSON(ctx context.Context, url string, into any) error {
	body, err := s.get(ctx, url)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("decode %s: %w", url, err)
	}
	return nil
}

func (s *GitHubSource) get(ctx context.Context, url string) ([]byte, error) {
	return s.fetch(ctx, url, "application/vnd.github+json")
}

// credential resolves the token once, on first use.
//
// Four sources, first non-empty wins. It lives here rather than on Config
// because a credential is the host's business: a Source for another forge
// brings its own variable and its own command, and nothing above the Source
// interface learns either name.
func (s *GitHubSource) credential() string {
	s.resolveOnce.Do(func() {
		s.resolved, s.resolvedFrom = s.findCredential()
	})
	return s.resolved
}

// findCredential returns the first non-empty token and where it came from.
func (s *GitHubSource) findCredential() (string, tokenOrigin) {
	if s.Token != "" {
		return s.Token, tokenOrigin{callerField: "GitHubSource.Token"}
	}
	if variable, value := tokenFromEnv(); value != "" {
		return value, tokenOrigin{variable: variable}
	}
	if s.TokenFunc != nil {
		if value := s.TokenFunc(); value != "" {
			return value, tokenOrigin{callerField: "GitHubSource.TokenFunc"}
		}
	}
	if command, value := tokenFromCommand(); value != "" {
		return value, tokenOrigin{command: command}
	}
	return "", tokenOrigin{}
}

// tokenOrigin is where a credential came from. A token GitHub rejects has to
// be fixed where it was supplied, so the 401 message names that place and the
// step that fixes it there. Exactly one field is set for a resolved token.
type tokenOrigin struct {
	// callerField is the GitHubSource field the calling program set.
	callerField string
	// variable is the environment variable that held the token.
	variable string
	// command is the command line that printed the token.
	command string
}

// rejected is the error for a 401: GitHub refused the token as sent.
func (o tokenOrigin) rejected(url string) error {
	switch {
	case o.callerField != "":
		return fmt.Errorf("github rejected the token this program set in %s for %s; "+
			"the program has to supply a token GitHub accepts", o.callerField, url)
	case o.variable != "":
		return fmt.Errorf("github rejected the token in $%s for %s; "+
			"set $%s to a token GitHub accepts, or unset it to use the next credential source",
			o.variable, url, o.variable)
	case o.command == DefaultTokenCommand:
		return fmt.Errorf("github rejected the token from `%s` for %s; run `gh auth login` to sign in again",
			o.command, url)
	case o.command != "":
		return fmt.Errorf("github rejected the token printed by $%s (`%s`) for %s; "+
			"make that command print a token GitHub accepts, or unset $%s to use `%s`",
			TokenCommandEnv, o.command, url, TokenCommandEnv, DefaultTokenCommand)
	default:
		return fmt.Errorf("github: 401 Unauthorized for %s to a request with no token", url)
	}
}

// fetch performs an authenticated GET. accept distinguishes an API read from an
// asset download; the redirect to the CDN that a download ends in drops the
// Authorization header on its own, since net/http does not carry credentials
// across hosts.
func (s *GitHubSource) fetch(ctx context.Context, url, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if !secure(req.URL) {
		return nil, fmt.Errorf("%w: %s", ErrInsecureURL, url)
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	token := s.credential()
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := s.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	resp, err := refusingPlaintextRedirects(client, url).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp, url, s.resolvedFrom)
	}

	return io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
}

// maxRedirects is net/http's own limit, kept for a client with no CheckRedirect.
const maxRedirects = 10

// refusingPlaintextRedirects returns a copy of client that refuses every hop of
// a redirect chain that is not https or loopback, before the hop is requested.
// A same-host hop keeps the Authorization header, so checking only the first
// and the last URL would let a plaintext hop in between carry the token. The
// copy shares the client's transport, and the caller's client is left as it is.
func refusingPlaintextRedirects(client *http.Client, url string) *http.Client {
	guarded := *client
	callerPolicy := client.CheckRedirect
	guarded.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !secure(req.URL) {
			return fmt.Errorf("%w: %s redirected to %s", ErrInsecureURL, url, req.URL)
		}
		if callerPolicy != nil {
			return callerPolicy(req, via)
		}
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return nil
	}
	return &guarded
}

// secure reports whether u is https, or any scheme to loopback, where no network
// sits between the two ends.
func secure(u *neturl.URL) bool {
	host := u.Hostname()
	return u.Scheme == "https" || host == "localhost" || net.ParseIP(host).IsLoopback()
}

// statusError turns a failed response into a message that names the likely
// cause. A bare "403 Forbidden" from GitHub is almost always rate limiting,
// which is fixed by a token rather than by retrying.
// The origin is the zero value when the request carried no token.
func statusError(resp *http.Response, url string, origin tokenOrigin) error {
	authenticated := origin != tokenOrigin{}
	switch {
	case resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0":
		return &rateLimitError{authenticated: authenticated, resets: resetTime(resp.Header.Get("X-RateLimit-Reset"))}
	case resp.StatusCode == http.StatusUnauthorized:
		return origin.rejected(url)
	case resp.StatusCode == http.StatusNotFound:
		return &notFoundError{url: url, authenticated: authenticated}
	default:
		return fmt.Errorf("github: %s for %s", resp.Status, url)
	}
}

// notFoundError is a 404 from GitHub. What a 404 means depends on the resource
// asked for: a release read, an asset, a compare between two tags. So fetch
// reports only the status, and a caller that knows the resource names the
// cause.
type notFoundError struct {
	url           string
	authenticated bool
}

func (e *notFoundError) Error() string {
	return "github: 404 Not Found for " + e.url
}

// getReleaseJSON reads a release endpoint, where a 404 means the repository
// shows the request no release, so it is [ErrNoRelease]. GitHub also answers
// 404 to an anonymous read of a private repository, so that possibility is
// named only when the request carried no token.
func (s *GitHubSource) getReleaseJSON(ctx context.Context, url string, into any) error {
	err := s.getJSON(ctx, url, into)
	var notFound *notFoundError
	if !errors.As(err, &notFound) {
		return err
	}
	if notFound.authenticated {
		return fmt.Errorf("%w: %s returned 404", ErrNoRelease, url)
	}
	return fmt.Errorf("%w: %s returned 404 to a request with no token, which is also GitHub's answer for a private repository",
		ErrNoRelease, url)
}

// rateLimitError names which ceiling was hit, because the two are different
// problems with different fixes.
//
// Each case gets its own message. Telling someone to set a token when the
// request already carried one reads as advice to configure something already
// configured. The authenticated case should be rare, so it says when the ceiling lifts rather
// than what to change — there is nothing to change.
type rateLimitError struct {
	// authenticated reports whether the request carried a token.
	authenticated bool
	// resets is when the ceiling lifts, or zero when the header was absent or
	// unusable.
	resets time.Time
}

func (e *rateLimitError) Error() string {
	resets := resetClock(e.resets)
	if e.authenticated {
		return fmt.Sprintf("github's authenticated rate limit (5,000/hour) is exhausted%s", resets)
	}
	return fmt.Sprintf(
		"github's anonymous rate limit (60/hour, shared by every host on this IP) is exhausted%s; "+
			"run `gh auth login`, or set GITHUB_TOKEN, for the 5,000/hour authenticated limit", resets)
}

// resetTime reads the reset header, an epoch integer, or returns zero when it
// is absent or unusable.
func resetTime(header string) time.Time {
	seconds, err := strconv.ParseInt(header, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

// resetClock renders the reset as a wall-clock time, or nothing when it is
// unknown.
//
// A time rather than a duration, because the message is read out of a state
// file long after the request that produced it and a duration would be counted
// from the wrong instant. The raw header is an epoch integer, which a reader
// cannot place at a glance.
func resetClock(resets time.Time) string {
	if resets.IsZero() {
		return ""
	}
	return "; resets at " + resets.UTC().Format("15:04") + " UTC"
}
