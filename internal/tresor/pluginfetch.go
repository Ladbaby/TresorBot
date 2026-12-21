package tresor

// Where the bridge plugin comes from.
//
// Tresor installs plugins from a bundle: a JSON object mapping relative file
// names to their contents, published on the plugin repository's Releases page
// along with a canonical source digest for each asset. TresorBot does not carry
// a copy of the plugin. Instead, at pairing time, it asks GitHub for the latest
// release, downloads the bridge bundle and its published digest, verifies the
// digest itself, and hands the bundle to Tresor's own install-remote endpoint,
// so Tresor performs the download, verification and activation exactly as it
// does for a plugin the operator typed in by hand.
//
// This keeps the bridge and the rest of Tresor's plugins on one release track:
// a plugin fix ships through Tresor-plugins, not through a TresorBot rebuild.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	// PluginReleasesRepo is the GitHub repository whose Releases carry the
	// published plugin bundles and their digests.
	PluginReleasesRepo = "Ladbaby/Tresor-plugins"

	// bridgeAssetPrefix names the bridge bundle among a release's assets.
	bridgeAssetPrefix = "tresorbot-bridge-"

	// digestsAssetName is the asset that lists every bundle's canonical source
	// digest. It is the trusted source for what a bundle should hash to.
	digestsAssetName = "plugin-digests.txt"

	// maxPluginAssetBytes bounds anything read from GitHub. Bundles are a few
	// kilobytes; a much larger answer is a wrong URL or a proxy page.
	maxPluginAssetBytes = 1 << 20
)

// releaseListURL is where the plugin repository's releases are listed. It is a
// variable so tests can point it at a local server; production leaves it alone.
var releaseListURL = "https://api.github.com/repos/" + PluginReleasesRepo + "/releases?per_page=10"

// BridgeBundle is one published bridge package ready to install.
type BridgeBundle struct {
	// Version is the manifest version declared inside the bundle.
	Version string
	// ID is the package id, always BridgePluginID.
	ID string
	// URL is the asset's download URL on GitHub.
	URL string
	// Digest is the canonical source digest of the files, as published.
	Digest string
	// Files maps relative file names to contents, verified against Digest.
	Files map[string]string
}

// publishedBridge is where the newest bridge bundle lives, before it is
// downloaded: just the release's asset URL and the URL of its digest file.
type publishedBridge struct {
	// Tag is the release tag the asset came from, for reporting.
	Tag string
	// Version is the version read out of the asset's file name, which is how the
	// plugin repository names its bundles: tresorbot-bridge-<version>.json.
	Version   string
	AssetURL  string
	DigestURL string
}

// latestPublishedBridge looks up the newest bridge bundle without downloading
// it. This is what the probe uses: naming the published version costs one API
// call, while verifying the bundle costs a download the operator has not asked
// for yet.
func latestPublishedBridge(ctx context.Context, client *http.Client) (publishedBridge, error) {
	release, err := latestRelease(ctx, client)
	if err != nil {
		return publishedBridge{}, err
	}
	out := publishedBridge{Tag: release.Tag}
	for _, a := range release.Assets {
		switch {
		case strings.HasPrefix(a.Name, bridgeAssetPrefix) && strings.HasSuffix(a.Name, ".json"):
			version := strings.TrimSuffix(strings.TrimPrefix(a.Name, bridgeAssetPrefix), ".json")
			out.Version = version
			out.AssetURL = a.URL
		case a.Name == digestsAssetName:
			out.DigestURL = a.URL
		}
	}
	if out.AssetURL == "" {
		return publishedBridge{}, fmt.Errorf("the latest %s release (%s) has no bridge bundle; install the bridge in Tresor by hand", PluginReleasesRepo, release.Tag)
	}
	if out.DigestURL == "" {
		return publishedBridge{}, fmt.Errorf("the latest %s release (%s) has no %s; install the bridge in Tresor by hand", PluginReleasesRepo, release.Tag, digestsAssetName)
	}
	return out, nil
}

// FindLatestBridge resolves the newest published bridge bundle and verifies it.
//
// The release list is read from GitHub's public API, the newest asset named
// tresorbot-bridge-<version>.json is picked, its bundle and the release's
// plugin-digests.txt are downloaded, and the bundle's canonical digest is
// compared with the published one before anything is returned. A mismatch is a
// refusal: it means the download is not the file the release says it is.
func FindLatestBridge(ctx context.Context) (BridgeBundle, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	pub, err := latestPublishedBridge(ctx, client)
	if err != nil {
		return BridgeBundle{}, err
	}
	digests, err := fetchText(ctx, client, pub.DigestURL)
	if err != nil {
		return BridgeBundle{}, fmt.Errorf("read the published plugin digests: %w", err)
	}
	raw, err := fetchText(ctx, client, pub.AssetURL)
	if err != nil {
		return BridgeBundle{}, fmt.Errorf("download the bridge bundle: %w", err)
	}
	var bundle struct {
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal([]byte(raw), &bundle); err != nil || len(bundle.Files) == 0 {
		return BridgeBundle{}, errors.New("the bridge bundle could not be read; is the release asset a packed plugin")
	}
	digest, err := canonicalDigest(bundle.Files)
	if err != nil {
		return BridgeBundle{}, err
	}
	want := publishedDigest(digests, pub.AssetURL)
	if want == "" {
		return BridgeBundle{}, fmt.Errorf("%s does not list %s; the release cannot be verified", digestsAssetName, assetName(pub.AssetURL))
	}
	if digest != want {
		return BridgeBundle{}, fmt.Errorf("the bridge bundle does not match its published digest (%s); refusing to install it", assetName(pub.AssetURL))
	}
	var manifest struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(bundle.Files["manifest.json"]), &manifest); err != nil || manifest.Version == "" {
		return BridgeBundle{}, errors.New("the bridge bundle has no readable manifest")
	}
	if manifest.ID != BridgePluginID {
		return BridgeBundle{}, fmt.Errorf("the bridge bundle declares package %q, expected %q", manifest.ID, BridgePluginID)
	}
	if manifest.Version != pub.Version {
		return BridgeBundle{}, fmt.Errorf("the release names the bridge %s but the bundle is %s; refusing to install it", pub.Version, manifest.Version)
	}
	return BridgeBundle{ID: manifest.ID, Version: manifest.Version, URL: pub.AssetURL, Digest: digest, Files: bundle.Files}, nil
}

// release is the slice of GitHub's release JSON this package needs.
type release struct {
	Tag    string
	Assets []struct{ Name, URL string }
}

func latestRelease(ctx context.Context, client *http.Client) (release, error) {
	// The answer is a list of releases, newest first. The newest one that carries
	// assets is used: a release created just to hold a tag can have none, and
	// picking it would report "no bridge bundle" while a usable release sits
	// right below it.
	var raw []struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	body, err := fetchJSON(ctx, client, releaseListURL)
	if err != nil {
		return release{}, fmt.Errorf("ask GitHub for the latest %s release: %w", PluginReleasesRepo, err)
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return release{}, errors.New("GitHub's release list could not be read")
	}
	for _, r := range raw {
		if r.Tag == "" || len(r.Assets) == 0 {
			continue
		}
		out := release{Tag: r.Tag}
		for _, a := range r.Assets {
			out.Assets = append(out.Assets, struct{ Name, URL string }{a.Name, a.URL})
		}
		return out, nil
	}
	// An empty array means the repository has no published release at all, which
	// is the one case an operator must fix by hand.
	return release{}, fmt.Errorf("%s has no published release yet", PluginReleasesRepo)
}

// fetchJSON reads a JSON document from GitHub, rejecting anything oversized.
func fetchJSON(ctx context.Context, client *http.Client, target string) ([]byte, error) {
	return fetch(ctx, client, target, "application/vnd.github+json")
}

func fetchText(ctx context.Context, client *http.Client, target string) (string, error) {
	raw, err := fetch(ctx, client, target, "text/plain")
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func fetch(ctx context.Context, client *http.Client, target, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "tresorbot-sun")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPluginAssetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPluginAssetBytes {
		return nil, errors.New("the answer from GitHub was too large")
	}
	return raw, nil
}

// publishedDigest picks the digest line for an asset out of plugin-digests.txt.
// Each line is "<digest>  <asset file name>", the same shape a sha256sum file
// uses, so the asset name comes from the URL's last path segment.
func publishedDigest(text, assetURL string) string {
	name := assetName(assetURL)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == name {
			return fields[0]
		}
	}
	return ""
}

func assetName(assetURL string) string {
	u, err := url.Parse(assetURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(u.Path, "/")
	return parts[len(parts)-1]
}

// canonicalDigest reproduces Tresor's source digest of a package: SHA-256 over
// each file in name order, each contributing "<name length>:<name><content
// length>:<content>". It has to match Tresor's own computation, because that is
// the digest Tresor records and the release publishes; computing it here lets
// Sun refuse a tampered download before asking Tresor to install it.
func canonicalDigest(files map[string]string) (string, error) {
	if len(files) == 0 {
		return "", errors.New("the package has no files")
	}
	if _, ok := files["manifest.json"]; !ok {
		return "", errors.New("the package has no manifest.json")
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		text := files[name]
		fmt.Fprintf(h, "%d:%s%d:%s", len(name), name, len(text), text)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
