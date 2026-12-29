package goselfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newGitHubServer(t *testing.T, handler http.HandlerFunc) *GitHubSource {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return &GitHubSource{
		Owner:      "datapointchris",
		Repo:       "tool",
		APIBase:    server.URL,
		HTTPClient: server.Client(),
	}
}

// withoutCredentials empties $GITHUB_TOKEN, $GH_TOKEN and the token command, so
// a test of the anonymous path cannot pick a credential up from the shell or
// from a CI job that exports the job token to its hooks.
func withoutCredentials(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv(TokenCommandEnv, "")
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()

	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubSourceLatestRelease(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/datapointchris/tool/releases/latest" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{
			"tag_name": "v1.2.0",
			"assets": []map[string]any{
				{"name": "tool_1.2.0_linux_amd64.tar.gz", "url": "http://example/assets/1", "size": 42},
			},
		})
	})

	release, err := source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if release.Tag != "v1.2.0" {
		t.Errorf("got tag %s", release.Tag)
	}
	if len(release.Assets) != 1 || release.Assets[0].Size != 42 {
		t.Errorf("got assets %+v", release.Assets)
	}
}

func TestGitHubSourceSendsAuthorizationAndVersionHeaders(t *testing.T) {
	var gotAuth, gotVersion string
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("X-GitHub-Api-Version")
		writeJSON(t, w, map[string]any{"tag_name": "v1.0.0"})
	})
	source.Token = "secret-token"

	if _, err := source.LatestRelease(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotVersion != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q", gotVersion)
	}
}

func TestGitHubSourceOmitsAuthorizationWithoutToken(t *testing.T) {
	withoutCredentials(t)
	var hadAuth bool
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, hadAuth = r.Header["Authorization"]
		writeJSON(t, w, map[string]any{"tag_name": "v1.0.0"})
	})

	if _, err := source.LatestRelease(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hadAuth {
		t.Error("sent an Authorization header without a token")
	}
}

// The anonymous and authenticated ceilings are different problems with
// different fixes, so the error carries which one was hit. It also carries
// when the ceiling lifts, read from the epoch reset header, or zero when the
// header is absent.
func TestGitHubSourceReportsWhichRateLimitWasHit(t *testing.T) {
	cases := map[string]struct {
		token      string
		resetEpoch string
		wantAuth   bool
		wantResets time.Time
	}{
		"anonymous":            {resetEpoch: "1700000000", wantResets: time.Unix(1700000000, 0)},
		"authenticated":        {token: "secret", resetEpoch: "1700000000", wantAuth: true, wantResets: time.Unix(1700000000, 0)},
		"reset header missing": {},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			withoutCredentials(t)
			source := newGitHubServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				if tc.resetEpoch != "" {
					w.Header().Set("X-RateLimit-Reset", tc.resetEpoch)
				}
				w.WriteHeader(http.StatusForbidden)
			})
			source.Token = tc.token

			_, err := source.LatestRelease(context.Background())
			var limit *rateLimitError
			if !errors.As(err, &limit) {
				t.Fatalf("err = %v, want a rate limit error", err)
			}
			if limit.authenticated != tc.wantAuth {
				t.Errorf("authenticated = %v, want %v", limit.authenticated, tc.wantAuth)
			}
			if !limit.resets.Equal(tc.wantResets) {
				t.Errorf("resets = %v, want %v", limit.resets, tc.wantResets)
			}
		})
	}
}

func TestGitHubSourceExplains404(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	withoutCredentials(t)

	_, err := source.LatestRelease(context.Background())
	if !errors.Is(err, ErrNoRelease) {
		t.Fatalf("got %v, want ErrNoRelease", err)
	}
}

func TestGitHubSourceReportsNoRelease(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{})
	})

	if _, err := source.LatestRelease(context.Background()); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("got %v, want ErrNoRelease", err)
	}
}

// GitHub's "latest release" endpoint excludes prereleases, so AllowPrerelease
// has to select the list endpoint instead. There the highest version wins over
// a draft, a tag that is no version, and a later patch to an older line.
func TestGitHubSourceAllowPrereleaseUsesListEndpoint(t *testing.T) {
	var requested string
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		requested = r.URL.Path
		writeJSON(t, w, []map[string]any{
			{"tag_name": "v2.0.0-rc.3", "draft": true, "prerelease": true},
			{"tag_name": "nightly", "draft": false, "prerelease": true},
			{"tag_name": "v1.0.1", "draft": false, "prerelease": false},
			{"tag_name": "v2.0.0-rc.2", "draft": false, "prerelease": true},
		})
	})
	source.AllowPrerelease = true

	release, err := source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if !strings.HasSuffix(requested, "/releases") {
		t.Errorf("requested %s, want the releases list", requested)
	}
	if release.Tag != "v2.0.0-rc.2" {
		t.Errorf("got %s, want the highest published version", release.Tag)
	}
	if !release.Prerelease {
		t.Error("Prerelease flag was not carried through")
	}
}

func TestGitHubSourceChangelogReturnsSubjectsOnly(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "compare/v1.0.0...v1.1.0") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{
			"commits": []map[string]any{
				{"commit": map[string]any{"message": "feat: add a thing\n\nlong body text"}},
				{"commit": map[string]any{"message": "fix: repair another"}},
				{"commit": map[string]any{"message": ""}},
			},
		})
	})

	subjects, err := source.Changelog(context.Background(), "v1.0.0", "v1.1.0")
	if err != nil {
		t.Fatalf("Changelog: %v", err)
	}
	want := []string{"feat: add a thing", "fix: repair another"}
	if len(subjects) != len(want) {
		t.Fatalf("got %v, want %v", subjects, want)
	}
	for i := range want {
		if subjects[i] != want[i] {
			t.Errorf("subject %d = %q, want %q", i, subjects[i], want[i])
		}
	}
}

func TestGitHubSourceDefaultAPIBase(t *testing.T) {
	source := &GitHubSource{Owner: "o", Repo: "r"}
	if got := source.url("releases/latest"); got != DefaultGitHubAPI+"/repos/o/r/releases/latest" {
		t.Errorf("got %s", got)
	}
}

// A GitHub Enterprise root is given with a path and possibly a trailing slash.
func TestGitHubSourceHonoursCustomAPIBase(t *testing.T) {
	source := &GitHubSource{Owner: "o", Repo: "r", APIBase: "https://git.example.com/api/v3/"}
	want := "https://git.example.com/api/v3/repos/o/r/releases/latest"
	if got := source.url("releases/latest"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestTokenFromEnv(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	if variable, got := tokenFromEnv(); variable != "" || got != "" {
		t.Errorf("got %q from %q, want nothing", got, variable)
	}

	t.Setenv("GH_TOKEN", "from-gh")
	if variable, got := tokenFromEnv(); variable != "GH_TOKEN" || got != "from-gh" {
		t.Errorf("got %q from %q, want from-gh from GH_TOKEN", got, variable)
	}

	// GITHUB_TOKEN takes precedence.
	t.Setenv("GITHUB_TOKEN", "from-github")
	if variable, got := tokenFromEnv(); variable != "GITHUB_TOKEN" || got != "from-github" {
		t.Errorf("got %q from %q, want from-github from GITHUB_TOKEN", got, variable)
	}
}

// A repository publishing several components interleaves their releases, and
// GitHub's "latest release" endpoint has no notion of which one is wanted — so a
// prefix has to select from the list, and the reported tag has to come back as a
// bare version so nothing downstream sees the repository's tag layout.
func TestGitHubSourceTagPrefixSelectsOneStream(t *testing.T) {
	var requested string
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		requested = r.URL.Path
		writeJSON(t, w, []map[string]any{
			{"tag_name": "v9.0.0", "draft": false},
			{"tag_name": "api/v3.1.0", "draft": false},
			{"tag_name": "cli/v1.2.0", "draft": false, "assets": []map[string]any{
				{"name": "tool_1.2.0_linux_amd64.tar.gz", "url": "http://example/assets/1"},
			}},
			{"tag_name": "cli/v1.1.0", "draft": false},
		})
	})
	source.TagPrefix = "cli/"

	release, err := source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if !strings.HasSuffix(requested, "/releases") {
		t.Errorf("requested %s, want the releases list", requested)
	}
	if release.Tag != "v1.2.0" {
		t.Errorf("got %q, want the prefix stripped to a bare version", release.Tag)
	}
	if len(release.Assets) != 1 {
		t.Errorf("assets not carried through: %v", release.Assets)
	}
}

// Creation order and version order disagree whenever a patch to an older line
// ships after a newer minor. Picking by position would offer a downgrade.
func TestGitHubSourceTagPrefixPicksHighestVersionNotNewest(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []map[string]any{
			{"tag_name": "cli/v1.4.1", "draft": false},
			{"tag_name": "cli/v1.5.0", "draft": false},
		})
	})
	source.TagPrefix = "cli/"

	release, err := source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if release.Tag != "v1.5.0" {
		t.Errorf("got %q, want the highest version", release.Tag)
	}
}

func TestGitHubSourceTagPrefixSkipsDraftsPrereleasesAndJunk(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []map[string]any{
			{"tag_name": "cli/v2.0.0", "draft": true},
			{"tag_name": "cli/v2.0.0-rc.1", "draft": false, "prerelease": true},
			{"tag_name": "cli/nightly", "draft": false},
			{"tag_name": "cli/v1.0.0", "draft": false},
		})
	})
	source.TagPrefix = "cli/"

	release, err := source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if release.Tag != "v1.0.0" {
		t.Errorf("got %q, want the newest released version", release.Tag)
	}

	source.AllowPrerelease = true
	release, err = source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease with prereleases: %v", err)
	}
	if release.Tag != "v2.0.0-rc.1" {
		t.Errorf("got %q, want the prerelease once allowed", release.Tag)
	}
}

// A repository with releases but none in the requested stream is ErrNoRelease,
// not a silent fall through to another component's release.
func TestGitHubSourceTagPrefixWithNoMatchingStream(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []map[string]any{{"tag_name": "v1.0.0", "draft": false}})
	})
	source.TagPrefix = "cli/"

	_, err := source.LatestRelease(context.Background())
	if !errors.Is(err, ErrNoRelease) {
		t.Fatalf("got %v, want ErrNoRelease", err)
	}
}

// The list interleaves every stream, so a stream can sit pages behind another.
// The search reads on until it finds the stream. When its page bound stops it
// first, the result says the search was incomplete rather than that the stream
// never released.
func TestGitHubSourceTagPrefixReadsPastAFullPage(t *testing.T) {
	otherStream := make([]map[string]any, releasesPerPage)
	for i := range otherStream {
		otherStream[i] = map[string]any{"tag_name": "api/v1.0.0"}
	}
	cases := map[string]struct {
		streamOnPage string
		wantTag      string
		wantErr      error
		wantRequests int
	}{
		"stream on the second page":  {streamOnPage: "2", wantTag: "v1.3.0", wantRequests: 2},
		"stream past the page bound": {wantErr: ErrReleaseSearchIncomplete, wantRequests: maxReleasePages},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			requests := 0
			source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Query().Get("page") == tc.streamOnPage {
					writeJSON(t, w, []map[string]any{{"tag_name": "cli/v1.3.0"}})
					return
				}
				writeJSON(t, w, otherStream)
			})
			source.TagPrefix = "cli/"

			release, err := source.LatestRelease(context.Background())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if release.Tag != tc.wantTag {
				t.Errorf("tag = %q, want %q", release.Tag, tc.wantTag)
			}
			if requests != tc.wantRequests {
				t.Errorf("made %d requests, want %d", requests, tc.wantRequests)
			}
		})
	}
}

// Release.Tag is a bare version, but compare resolves git refs and the refs in
// the repository are the prefixed ones.
func TestGitHubSourceChangelogRestoresTagPrefix(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "compare/cli/v1.0.0...cli/v1.1.0") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{
			"commits": []map[string]any{{"commit": map[string]any{"message": "feat: a thing"}}},
		})
	})
	source.TagPrefix = "cli/"

	subjects, err := source.Changelog(context.Background(), "v1.0.0", "v1.1.0")
	if err != nil {
		t.Fatalf("Changelog: %v", err)
	}
	if len(subjects) != 1 || subjects[0] != "feat: a thing" {
		t.Errorf("got %v", subjects)
	}
}

// [Result.From] and [Result.To] always carry a "v", and a repository tagged
// 1.2.3 has no such ref for compare to resolve.
func TestGitHubSourceChangelogFindsTagsWithoutAV(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/compare/1.0.0...1.1.0") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(t, w, map[string]any{
			"commits": []map[string]any{{"commit": map[string]any{"message": "feat: a thing"}}},
		})
	})

	subjects, err := source.Changelog(context.Background(), "v1.0.0", "v1.1.0")
	if err != nil {
		t.Fatalf("Changelog: %v", err)
	}
	if len(subjects) != 1 || subjects[0] != "feat: a thing" {
		t.Errorf("got %v", subjects)
	}
}

// browser_download_url is a github.com link that ignores an Authorization
// header, so a private repository answers it with 404 no matter how good the
// token is. Downloads have to go through the API asset endpoint, which
// authenticates — and that endpoint returns metadata unless asked for bytes.
func TestGitHubSourceDownloadsThroughTheAPIAssetEndpoint(t *testing.T) {
	var gotPath, gotAccept, gotAuth string
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			writeJSON(t, w, map[string]any{
				"tag_name": "v1.2.0",
				"assets": []map[string]any{{
					"name":                 "tool_1.2.0_linux_amd64.tar.gz",
					"url":                  "http://" + r.Host + "/repos/datapointchris/tool/releases/assets/7",
					"browser_download_url": "http://" + r.Host + "/downloads/never-use-this",
				}},
			})
			return
		}
		gotPath = r.URL.Path
		gotAccept = r.Header.Get("Accept")
		gotAuth = r.Header.Get("Authorization")
		if _, err := w.Write([]byte("archive-bytes")); err != nil {
			t.Fatal(err)
		}
	})
	source.Token = "secret"

	release, err := source.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}

	body, err := source.Download(context.Background(), release.Assets[0])
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if string(body) != "archive-bytes" {
		t.Errorf("got %q", body)
	}
	if !strings.HasSuffix(gotPath, "/releases/assets/7") {
		t.Errorf("downloaded from %s, want the API asset endpoint", gotPath)
	}
	if gotAccept != "application/octet-stream" {
		t.Errorf("Accept = %q, want octet-stream so the endpoint serves bytes", gotAccept)
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q, want the token so private assets resolve", gotAuth)
	}
}

// The checksum and the asset come down the same way, so a plaintext base URL
// would let one attacker on the path replace both and pass verification.
func TestAPlaintextURLIsRefusedBeforeAnyRequest(t *testing.T) {
	withoutCredentials(t)
	source := &GitHubSource{Owner: "datapointchris", Repo: "tool", APIBase: "http://api.example.invalid"}

	_, err := source.LatestRelease(context.Background())
	if !errors.Is(err, ErrInsecureURL) {
		t.Fatalf("err = %v, want ErrInsecureURL", err)
	}
}

// A same-host hop keeps the Authorization header, so a plaintext hop anywhere
// in a redirect chain is refused before it is requested.
func TestAPlaintextRedirectIsRefusedBeforeItIsFollowed(t *testing.T) {
	source := newGitHubServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://plaintext.example.invalid/releases/latest", http.StatusFound)
	})
	source.Token = "secret"

	_, err := source.LatestRelease(context.Background())
	if !errors.Is(err, ErrInsecureURL) {
		t.Fatalf("err = %v, want ErrInsecureURL", err)
	}
}
