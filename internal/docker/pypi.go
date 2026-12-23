package docker

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/seznam/jailoc/internal/agent"
)

// pypiAPI is the PyPI JSON API that publishes the upload times of package
// releases.
const pypiAPI = "https://pypi.org/pypi"

// resolvePyPI returns p for version of pkg: p itself when it is for version,
// otherwise p with Version set and Uploaded the time PyPI received the last
// file of that release; the rest of p is kept. The optional trailing ca is an
// additional CA bundle trusted, on top of the system roots, for that request;
// see optionalBuildCA.
func resolvePyPI(ctx context.Context, apiBase, pkg string, p agent.PyPI, version string, ca ...*BuildCA) (agent.PyPI, error) {
	if version == p.Version {
		return p, nil
	}
	var release struct {
		URLs []struct {
			Uploaded string `json:"upload_time_iso_8601"`
		} `json:"urls"`
	}
	rawURL := fmt.Sprintf("%s/%s/%s/json", apiBase, url.PathEscape(pkg), url.PathEscape(version))
	if err := fetchJSON(ctx, rawURL, "application/json", &release, ca); err != nil {
		return agent.PyPI{}, fmt.Errorf("fetch release %s of %s: %w", version, pkg, err)
	}
	var last time.Time
	for _, u := range release.URLs {
		t, err := time.Parse(time.RFC3339, u.Uploaded)
		if err != nil {
			return agent.PyPI{}, fmt.Errorf("release %s of %s: upload time %q: %w", version, pkg, u.Uploaded, err)
		}
		if t.After(last) {
			last = t
		}
	}
	if last.IsZero() {
		return agent.PyPI{}, fmt.Errorf("release %s of %s has no files on PyPI", version, pkg)
	}
	// --exclude-newer is exclusive, so the cutoff is the next full second.
	p.Version, p.Uploaded = version, last.Truncate(time.Second).Add(time.Second).UTC().Format(time.RFC3339)
	return p, nil
}
