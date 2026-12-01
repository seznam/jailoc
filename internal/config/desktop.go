package config

import (
	"fmt"
	"regexp"
)

// DefaultChromeVersion is the Google Chrome version installed into the
// desktop layer when desktop.chrome is on and desktop.chrome_version is
// unset. It is bumped with each jailoc release, like the harness versions,
// together with DefaultChromeSHA256. Google's package pool keeps older
// versions, so the pinned one stays installable after newer releases.
const DefaultChromeVersion = "158.0.8127.107"

// DefaultChromeSHA256 holds the SHA256 of the google-chrome-stable package of
// DefaultChromeVersion per Debian architecture, as listed in Google's signed
// apt index (dists/stable/main/binary-<arch>/Packages).
var DefaultChromeSHA256 = map[string]string{
	"amd64": "fad824640cf22c30d0107952e4fa725da307e249e3401ffce67106e9229d6c78",
	"arm64": "5219b93ae567c8ccc4e80626d1c5f959147222caee961b8efa6bd2f60f1b9fa5",
}

// chromeVersionRe matches the four-part version of a Chrome package. Channel
// names such as stable are rejected: the layer is rebuilt only when its
// Dockerfile, which holds the version, changes.
var chromeVersionRe = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)

// ValidChromeVersion reports whether v is an exact four-part Chrome version
// such as DefaultChromeVersion.
func ValidChromeVersion(v string) bool { return chromeVersionRe.MatchString(v) }

// Desktop is a [<scope>.desktop] table: the desktop of a workspace VM.
// Unset workspace fields inherit the [defaults.desktop] values.
type Desktop struct {
	// Enable runs a desktop in the VM, served at
	// https://desktop.<workspace>.jailoc.local; unset means off.
	Enable *bool `toml:"enable,omitempty"`
	// Chrome adds Google Chrome to the desktop, reachable by agents over the
	// Chrome DevTools Protocol on guest loopback port ChromeCDPPort; unset
	// means off. It needs Enable.
	Chrome *bool `toml:"chrome,omitempty"`
	// ChromeVersion is the exact Chrome version to install instead of
	// DefaultChromeVersion. It needs Chrome.
	ChromeVersion string `toml:"chrome_version,omitempty"`
}

// Get returns the settings of a desktop table, or no settings when the table
// is absent.
func (d *Desktop) Get() Desktop {
	if d == nil {
		return Desktop{}
	}
	return *d
}

// withLegacyEnable returns the settings of a desktop table with the
// deprecated enable_desktop key of its scope standing in for an unset
// desktop.enable.
func withLegacyEnable(table *Desktop, legacy *bool) Desktop {
	d := table.Get()
	if d.Enable == nil {
		d.Enable = legacy
	}
	return d
}

// DesktopSettings returns the [defaults.desktop] settings, including the
// deprecated [defaults] enable_desktop.
func (d Defaults) DesktopSettings() Desktop {
	return withLegacyEnable(d.Desktop, d.LegacyEnableDesktop)
}

// DesktopSettings returns the workspace's desktop settings, including its
// deprecated enable_desktop.
func (w Workspace) DesktopSettings() Desktop {
	return withLegacyEnable(w.Desktop, w.LegacyEnableDesktop)
}

// legacyEnableDesktop rejects a scope that sets both the deprecated
// enable_desktop and desktop.enable. table is the desktop table of the scope,
// for example "workspaces.w.desktop".
func legacyEnableDesktop(table string, desktop *Desktop, legacy *bool) error {
	if legacy == nil || desktop.Get().Enable == nil {
		return nil
	}
	return fmt.Errorf("enable_desktop and [%s] enable are both set; keep only [%s] enable", table, table)
}

// validateDesktop checks the desktop table of one scope. scope names it in
// errors ("defaults" or `workspace "x"`); own holds the scope's settings and
// enable and chrome are the values the scope ends up with (the workspace
// value over the defaults one). Chrome and its version are only accepted
// where they take effect.
func validateDesktop(scope string, own Desktop, enable, chrome bool) error {
	if own.ChromeVersion != "" && !chromeVersionRe.MatchString(own.ChromeVersion) {
		return fmt.Errorf("%s: invalid desktop.chrome_version %q: must be an exact four-part version such as %s", scope, own.ChromeVersion, DefaultChromeVersion)
	}
	if own.Chrome != nil && *own.Chrome && !enable {
		return fmt.Errorf("%s: desktop.chrome requires desktop.enable = true", scope)
	}
	if own.ChromeVersion != "" && !enable {
		return fmt.Errorf("%s: desktop.chrome_version requires desktop.enable = true", scope)
	}
	if own.ChromeVersion != "" && !chrome {
		return fmt.Errorf("%s: desktop.chrome_version requires desktop.chrome = true", scope)
	}
	return nil
}

// ResolveDesktop returns whether the desktop and Chrome run in a workspace
// whose desktop table is ws, over the defaults table. Chrome is part of the
// desktop, so it runs only when the desktop does.
func ResolveDesktop(defaults, ws Desktop) (enable, chrome bool) {
	enable = explicitTrue(defaults.Enable, ws.Enable)
	chrome = enable && explicitTrue(defaults.Chrome, ws.Chrome)
	return enable, chrome
}
