package environments

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// OfficialRepo is where official environment bundles are published.
const OfficialRepo = "Ladbaby/TresorBot-environments"

// officialReleaseBase is the release the catalogue is read from. It tracks
// "latest" rather than a pinned tag on purpose: the point of fetching at runtime
// is that a new adapter ships without a new Sun binary.
const officialReleaseBase = "https://github.com/" + OfficialRepo + "/releases/latest/download"

// OfficialBaseEnv overrides where the official catalogue is read from.
//
// This exists so an install can be exercised end to end against a local fixture
// server: publishing a release merely to test one is a public, irreversible act
// on a real repository, and the only thing a real release proves that a fixture
// does not is GitHub's redirect chain, which does not change per version.
//
// It is read from the environment only, never from config: a Sun that silently
// installed from somewhere else because of a config file would be a supply-chain
// hole, whereas an operator who exported a variable knows what they did.
const OfficialBaseEnv = "TRESORBOT_OFFICIAL_BASE"

// officialBase is the base URL in force for this process.
func officialBase() string {
	if override := strings.TrimSpace(os.Getenv(OfficialBaseEnv)); override != "" {
		return strings.TrimRight(override, "/")
	}
	return officialReleaseBase
}

// OfficialBaseURL reports the base the catalogue would use, for diagnostics.
func OfficialBaseURL() string { return officialBase() }

// CatalogueMaxBytes bounds digests.txt. It holds one short line per adapter, so
// anything near this limit is not a digest list.
const CatalogueMaxBytes = 512 << 10

// officialReleaseHost is where the redirect chain starts and may legitimately
// stay for one hop.
const officialReleaseHost = "github.com"

// officialAssetHosts are the storage hosts a release asset is finally served
// from.
var officialAssetHosts = map[string]bool{
	"release-assets.githubusercontent.com": true,
	"objects.githubusercontent.com":        true,
}

// officialReleasePathPrefix is the path a redirect may stay on github.com for.
// Anything else on that host is a different page, not this release.
const officialReleasePathPrefix = "/" + OfficialRepo + "/releases/"

// CatalogueEntry is one official environment available for install.
type CatalogueEntry struct {
	// Name is the adapter name, which is also its directory under the catalogue
	// and the value an install request names.
	Name string `json:"name"`
	// Version is the adapter version the release publishes.
	Version string `json:"version"`
	// Asset is the bundle file name within the release.
	Asset string `json:"asset"`
	// Digest is the pinned SourceDigest for the bundle. Sun always passes it, so
	// an install can never complete unverified.
	Digest string `json:"digest"`
	// URL is the resolved asset URL.
	URL string `json:"url"`
	// Installed reports that a copy is already on disk.
	Installed bool `json:"installed"`
	// InstalledVersion is the version on disk, which may differ from Version.
	InstalledVersion string `json:"installed_version,omitempty"`
}

// CatalogueError is a fetch failure that the dashboard should show rather than
// hide: an empty list with no explanation looks like an empty release.
type CatalogueError struct {
	Message string
}

// RedirectPolicy allows one redirect, and only to a GitHub asset host.
//
// It is exported through Client() so the installer and the catalogue fetch share
// exactly one policy; a second copy would drift.
func redirectPolicy(req *http.Request, via []*http.Request) error {
	// GitHub answers a release download in two steps:
	//
	//   /releases/latest/download/X  ->  /releases/download/<tag>/X   (github.com)
	//   /releases/download/<tag>/X   ->  release-assets.githubusercontent.com
	//
	// So two hops are legitimate, and the first one stays on github.com but must
	// remain inside this repository's release path. Anything else -- a different
	// repo, a different path, an extra hop -- is refused.
	if len(via) > 2 {
		return fmt.Errorf("refusing to follow redirect to %s: too many hops", req.URL.Redacted())
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing to follow redirect to %s: not https", req.URL.Redacted())
	}

	// An explicit override means the operator is pointing Sun at their own fixture,
	// so the fixture's host is the authority for this process. Without that, a
	// local test server could not serve the bundles it advertises.
	if override := strings.TrimSpace(os.Getenv(OfficialBaseEnv)); override != "" {
		if base, err := url.Parse(override); err == nil && base.Hostname() != "" {
			if req.URL.Hostname() == base.Hostname() {
				return nil
			}
		}
	}

	host := req.URL.Hostname()
	if officialAssetHosts[host] {
		return nil
	}
	if host == officialReleaseHost && strings.HasPrefix(req.URL.Path, officialReleasePathPrefix) {
		return nil
	}
	return fmt.Errorf("refusing to follow redirect to %s: not a release asset host", req.URL.Redacted())
}

// Client returns the HTTP client used for official downloads.
//
// adapters.Install refuses redirects outright, which is right for a
// caller-supplied URL but wrong for a GitHub release asset. Passing this client
// restores exactly the one hop needed and nothing more.
func Client() *http.Client {
	return &http.Client{
		Timeout:       2 * time.Minute,
		CheckRedirect: redirectPolicy,
	}
}

// catalogueCache holds the last successful parse so opening the tab repeatedly
// does not hammer GitHub. Failures are not cached, so Retry always re-fetches.
var catalogueCache struct {
	sync.Mutex
	entries []CatalogueEntry
	at      time.Time
	ok      bool
}

// CatalogueTTL is how long a fetched catalogue is reused.
const CatalogueTTL = 5 * time.Minute

// ResetCatalogueCache clears the cache. Used by tests and by the dashboard's
// Retry action.
func ResetCatalogueCache() {
	catalogueCache.Lock()
	defer catalogueCache.Unlock()
	catalogueCache.ok = false
	catalogueCache.entries = nil
	catalogueCache.at = time.Time{}
}

// FetchCatalogue returns the official environments, newest fetch first cached.
//
// A non-nil error means the list could not be read; callers should surface it
// next to an empty list, because "no environments available" and "GitHub is
// unreachable" need different fixes.
func FetchCatalogue(ctx context.Context, client *http.Client) ([]CatalogueEntry, error) {
	catalogueCache.Lock()
	if catalogueCache.ok && time.Since(catalogueCache.at) < CatalogueTTL {
		entries := catalogueCache.entries
		catalogueCache.Unlock()
		return entries, nil
	}
	catalogueCache.Unlock()

	if client == nil {
		client = Client()
	}

	base := officialBase()
	body, err := fetchSmall(ctx, client, base+"/digests.txt", CatalogueMaxBytes)
	if err != nil {
		return nil, err
	}

	entries, err := ParseCatalogue(body, base)
	if err != nil {
		return nil, err
	}

	catalogueCache.Lock()
	catalogueCache.entries = entries
	catalogueCache.at = time.Now()
	catalogueCache.ok = true
	catalogueCache.Unlock()

	return entries, nil
}

// ParseCatalogue reads the digest list published beside a release.
//
// The format is one line per adapter: asset, digest, and name@version separated
// by runs of whitespace. pack.mjs writes two spaces and pads no columns, so
// splitting on fields rather than fixed columns is the only correct parse.
func ParseCatalogue(body []byte, base string) ([]CatalogueEntry, error) {
	base = strings.TrimSuffix(base, "/")
	seen := map[string]bool{}
	var entries []CatalogueEntry

	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" {
			continue
		}

		fields := strings.Fields(text)
		if len(fields) != 3 {
			return nil, fmt.Errorf("digests.txt line %d: expected 3 fields, found %d", line, len(fields))
		}

		asset, digest, nameAtVersion := fields[0], fields[1], fields[2]

		// A digest that is not 64 lowercase hex characters would be rejected by
		// install anyway; rejecting it here says which line is wrong.
		if raw, err := hex.DecodeString(digest); err != nil || len(raw) != 32 || strings.ToLower(digest) != digest {
			return nil, fmt.Errorf("digests.txt line %d: digest is not 64 lowercase hex characters", line)
		}

		name, version, ok := strings.Cut(nameAtVersion, "@")
		if !ok || version == "" {
			return nil, fmt.Errorf("digests.txt line %d: expected name@version, found %q", line, nameAtVersion)
		}
		if !ValidateEnvironmentName(name) {
			return nil, fmt.Errorf("digests.txt line %d: %q is not a valid environment name", line, name)
		}
		if seen[name] {
			return nil, fmt.Errorf("digests.txt line %d: duplicate entry for %q", line, name)
		}
		seen[name] = true

		// The asset name is what gets appended to the base URL, so a value with a
		// separator could point the download at a different path entirely.
		if strings.ContainsAny(asset, "/\\?#") {
			return nil, fmt.Errorf("digests.txt line %d: asset name %q is not a plain file name", line, asset)
		}

		entries = append(entries, CatalogueEntry{
			Name:    name,
			Version: version,
			Asset:   asset,
			Digest:  digest,
			URL:     base + "/" + url.PathEscape(asset),
		})
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read digests.txt: %w", err)
	}
	if len(entries) == 0 {
		return nil, errors.New("digests.txt lists no environments")
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}

// fetchSmall downloads a small document with a size cap.
func fetchSmall(ctx context.Context, client *http.Client, rawURL string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("could not reach %s: %w", rawURL, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("could not read the official list: %s", response.Status)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("could not read the official list: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, errors.New("the official list is larger than expected")
	}
	return body, nil
}

// MarkInstalled annotates entries with what is already on disk, so the dashboard
// can show "Installed" without a second lookup.
func MarkInstalled(entries []CatalogueEntry, installed []InstalledVersion) []CatalogueEntry {
	byName := make(map[string]string, len(installed))
	for _, item := range installed {
		byName[item.Name] = item.Version
	}
	for i := range entries {
		if version, ok := byName[entries[i].Name]; ok {
			entries[i].Installed = true
			entries[i].InstalledVersion = version
		}
	}
	return entries
}

// InstalledVersion is the minimum an installed adapter is known by here.
type InstalledVersion struct {
	Name    string
	Version string
}
