package workspace_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestResolveBinaries(t *testing.T) {
	t.Parallel()

	const hexA = "0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"
	const hexB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	tests := []struct {
		name     string
		defaults []config.Binary
		ws       []config.Binary
		want     []config.Binary
		errSubst string
	}{
		{name: "none"},
		{
			name:     "defaults inherited and normalized",
			defaults: []config.Binary{{URL: "https://example.com/dl/tool", Hash: "sha256:" + hexA}},
			want:     []config.Binary{{URL: "https://example.com/dl/tool", Hash: "sha256:" + strings.ToLower(hexA), Name: "tool"}},
		},
		{
			name:     "workspace overrides and removes",
			defaults: []config.Binary{{URL: "https://example.com/a", Hash: "sha256:" + hexA}, {URL: "https://example.com/b", Hash: "sha256:" + hexA}, {URL: "https://example.com/c", Hash: "sha256:" + hexA}},
			ws:       []config.Binary{{URL: "https://example.org/a2", Name: "a", Hash: "sha256:" + hexB}, {Name: "b"}},
			want: []config.Binary{
				{URL: "https://example.org/a2", Hash: "sha256:" + hexB, Name: "a"},
				{URL: "https://example.com/c", Hash: "sha256:" + strings.ToLower(hexA), Name: "c"},
			},
		},
		{
			name:     "invalid workspace entry",
			ws:       []config.Binary{{URL: "http://example.com/a", Hash: "sha256:" + hexA}},
			errSubst: "https",
		},
		{
			name:     "duplicate names",
			ws:       []config.Binary{{URL: "https://example.com/a", Hash: "sha256:" + hexA}, {URL: "https://example.org/a", Hash: "sha256:" + hexB}},
			errSubst: "duplicate binary name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults:   config.Defaults{Binaries: tt.defaults},
				Workspaces: map[string]config.Workspace{"test": {Paths: []string{"/data"}, Binaries: tt.ws}},
			}
			got, err := workspace.Resolve(cfg, "test")
			if tt.errSubst != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errSubst) {
					t.Fatalf("Resolve error = %v, want substring %q", err, tt.errSubst)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve failed: %v", err)
			}
			if !slices.Equal(got.Binaries, tt.want) {
				t.Errorf("Binaries = %+v, want %+v", got.Binaries, tt.want)
			}
		})
	}
}
