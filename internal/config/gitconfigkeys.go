package config

import (
	"fmt"
	"path"
	"strings"
)

// DefaultGitConfigKeys are the Git variables git_config copies into the
// guest when git_config_keys is unset: identity, signing, the ignore and
// attributes files, the commit template and common workflow settings and
// aliases. include.path and includeIf.path are always followed.
var DefaultGitConfigKeys = []string{
	"user.name",
	"user.email",
	"user.signingKey",
	"commit.gpgSign",
	"commit.template",
	"tag.gpgSign",
	"gpg.format",
	"gpg.ssh.allowedSignersFile",
	"core.excludesFile",
	"core.attributesFile",
	"core.autocrlf",
	"init.defaultBranch",
	"pull.rebase",
	"push.autoSetupRemote",
	"merge.conflictStyle",
	"diff.algorithm",
	"alias.*",
}

// splitGitConfigKey returns the lower-case section and key of a Git variable
// name or git_config_keys pattern, section[.subsection].key, without the
// subsection.
func splitGitConfigKey(name string) (section, key string, ok bool) {
	first, last := strings.IndexByte(name, '.'), strings.LastIndexByte(name, '.')
	if first <= 0 || last == len(name)-1 {
		return "", "", false
	}
	return strings.ToLower(name[:first]), strings.ToLower(name[last+1:]), true
}

// validateGitConfigKeys checks git_config_keys patterns.
func validateGitConfigKeys(patterns []string) error {
	for _, p := range patterns {
		section, key, ok := splitGitConfigKey(p)
		if !ok {
			return fmt.Errorf("git_config_keys: invalid entry %q: must be section.key, section.subsection.key or a pattern such as alias.*", p)
		}
		for _, part := range []string{section, key} {
			if _, err := path.Match(part, ""); err != nil {
				return fmt.Errorf("git_config_keys: invalid entry %q: %w", p, err)
			}
		}
	}
	return nil
}

// GitConfigKeyAllowed reports whether a git_config_keys pattern matches the
// Git variable in section (without subsection) and key, compared without
// letter case.
func GitConfigKeyAllowed(patterns []string, section, key string) bool {
	section, key = strings.ToLower(section), strings.ToLower(key)
	for _, p := range patterns {
		ps, pk, ok := splitGitConfigKey(p)
		if !ok {
			continue
		}
		if s, _ := path.Match(ps, section); s {
			if k, _ := path.Match(pk, key); k {
				return true
			}
		}
	}
	return false
}
