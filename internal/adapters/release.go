package adapters

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// releaseAssetHosts are the storage hosts GitHub redirects release assets to.
var releaseAssetHosts = map[string]bool{
	"release-assets.githubusercontent.com": true,
	"objects.githubusercontent.com":        true,
}

// GitHubReleaseClient returns an HTTP client that follows a GitHub release
// download to its asset storage.
//
// adapters.Install refuses redirects by default, which is right for an
// arbitrary URL typed by a caller. A published adapter bundle lives on a
// GitHub release, and GitHub answers that download with a redirect chain:
//
//	/releases/latest/download/X -> /releases/download/<tag>/X (github.com)
//	/releases/download/<tag>/X  -> release-assets.githubusercontent.com
//
// This client allows that chain and nothing else. repo restricts the download
// to one repository's release path when non-empty; empty accepts any
// github.com/<owner>/<repo>/releases/ path, which is what an operator-supplied
// bundle URL needs. Callers pass the client in InstallInput.Client.
func GitHubReleaseClient(repo string) *http.Client {
	repo = strings.Trim(repo, "/")
	prefix := "/" + repo + "/releases/"
	return &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 2 {
				return fmt.Errorf("refusing to follow redirect to %s: too many hops", req.URL.Redacted())
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("refusing to follow redirect to %s: not https", req.URL.Redacted())
			}
			host := req.URL.Hostname()
			if releaseAssetHosts[host] {
				return nil
			}
			if host == "github.com" {
				path := req.URL.Path
				if repo != "" && strings.HasPrefix(path, prefix) {
					return nil
				}
				if repo == "" && githubReleasePath(path) {
					return nil
				}
			}
			return fmt.Errorf("refusing to follow redirect to %s: not a GitHub release asset", req.URL.Redacted())
		},
	}
}

// githubReleasePath reports whether path has the shape
// /<owner>/<repo>/releases/... on github.com.
func githubReleasePath(path string) bool {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	return len(parts) >= 4 && parts[0] != "" && parts[1] != "" && parts[2] == "releases"
}
