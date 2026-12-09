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

// uvImage is the uv image whose binary installs the Python package of a
// harness.
const uvImage = "ghcr.io/astral-sh/uv:0.13.13@sha256:b22461f453ec935bce4a4c3f81f6a0b108868936a28d19ba268187a561bb27af"

// resolvePyPI returns p for version of pkg: p itself when it is for version,
// otherwise p with the time PyPI received the last file of that release. The
// optional trailing ca is an additional CA bundle trusted, on top of the
// system roots, for that request; see optionalBuildCA.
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
	return agent.PyPI{Version: version, Uploaded: last.Truncate(time.Second).Add(time.Second).UTC().Format(time.RFC3339)}, nil
}

// pypiInstall returns the instructions that install the Python package of h
// with uv, together with the dependency releases PyPI had when it received
// the last file of h's release. The virtual environment and the entry points
// belong to root, so the agent can't replace them; the bytecode is compiled
// at build time because the agent can't write __pycache__ there. uv uses the
// interpreter of the base image, trusts the CA bundle of the build through
// UV_SYSTEM_CERTS and keeps its cache in a BuildKit cache mount; see
// forBuilder for the classic builder.
func pypiInstall(h agent.Harness) string {
	return fmt.Sprintf("COPY --from=%s /uv /usr/local/bin/uv\n"+
		"RUN --mount=type=cache,target=/root/.cache/uv UV_TOOL_DIR=/opt/uv-tools UV_TOOL_BIN_DIR=/usr/local/bin UV_PYTHON_DOWNLOADS=never UV_LINK_MODE=copy \\\n"+
		"    uv tool install --python /usr/bin/python3 --compile-bytecode --exclude-newer %s '%s==%s' \\\n"+
		"    && if [ -n \"$%s\" ]; then rm -rf /root/.cache/uv; fi\n", uvImage, h.PyPI.Uploaded, h.Package, h.Version, cleanCachesArg)
}
