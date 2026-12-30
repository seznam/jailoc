// Package embed provides access to bundled workspace image and TUI assets.
package embed

import _ "embed"

//go:embed assets/Dockerfile
var dockerfileBytes []byte

//go:embed assets/docker.Dockerfile
var dockerLayerBytes []byte

//go:embed assets/desktop.Dockerfile
var desktopLayerBytes []byte

//go:embed assets/chrome.Dockerfile
var chromeLayerBytes []byte

//go:embed assets/selkies-clipboard.py
var selkiesClipboardPatch string

//go:embed assets/desktop-icon.png
var desktopIconPNG []byte

//go:embed assets/tui-opencode1.js
var tuiPluginOpenCode1JS []byte

//go:embed assets/tui-opencode2.js
var tuiPluginOpenCode2JS []byte

//go:embed assets/tui-plugin.json
var tuiPluginJSON []byte

//go:embed assets/pi.js
var piExtensionJS []byte

//go:embed assets/statusline.mjs
var statusLineJS []byte

//go:embed assets/claude-job-dir-hook.mjs
var claudeJobDirHookJS []byte

// Dockerfile returns the embedded fallback Dockerfile bytes.
func Dockerfile() []byte { return dockerfileBytes }

// DockerLayer returns the stages of the embedded Docker layer Dockerfile;
// they leave the files to copy onto the base image in the docker stage's /out.
func DockerLayer() []byte { return dockerLayerBytes }

// DesktopLayer returns the embedded desktop layer: a RUN fragment that installs
// the Selkies desktop packages as root on a Debian or Ubuntu base image.
func DesktopLayer() []byte { return desktopLayerBytes }

// ChromeLayer returns the embedded Chrome layer: a RUN fragment that installs
// the Google Chrome version named by the JAILOC_CHROME_VERSION build argument
// as root on a Debian or Ubuntu base image.
func ChromeLayer() []byte { return chromeLayerBytes }

// SelkiesClipboardPatch adapts the bundled clipboard codec to the proxy CSP.
func SelkiesClipboardPatch() string { return selkiesClipboardPatch }

// DesktopIcon returns the 512x512 PNG jailoc icon of the desktop web app.
func DesktopIcon() []byte { return desktopIconPNG }

// TUIPluginOpenCode1JS returns the embedded TUI plugin JavaScript for
// OpenCode 1.
func TUIPluginOpenCode1JS() []byte { return tuiPluginOpenCode1JS }

// TUIPluginOpenCode2JS returns the embedded TUI plugin JavaScript for
// OpenCode 2.
func TUIPluginOpenCode2JS() []byte { return tuiPluginOpenCode2JS }

// TUIPluginJSON returns the embedded TUI plugin package.json bytes.
func TUIPluginJSON() []byte { return tuiPluginJSON }

// PiExtensionJS returns the embedded extension of pi and OmO.
func PiExtensionJS() []byte { return piExtensionJS }

// StatusLineJS returns the embedded status line script of Claude Code.
func StatusLineJS() []byte { return statusLineJS }

// ClaudeJobDirHookJS returns the embedded PreToolUse hook script of Claude Code
// that expands a leading cd $CLAUDE_JOB_DIR in Bash commands.
func ClaudeJobDirHookJS() []byte { return claudeJobDirHookJS }
