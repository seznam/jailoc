package cmd

import (
	"slices"
	"testing"
)

func TestCheckSharedFlags(t *testing.T) {
	t.Parallel()
	on, off := true, false
	tests := []struct {
		name      string
		workspace string
		changed   []string
		images    *bool
		wantErr   string
	}{
		{name: "defaults with workspace", workspace: "ws", images: &on},
		{name: "explicit images without workspace", changed: []string{cleanImages}, images: &on},
		{name: "images off with workspace", workspace: "ws", changed: []string{cleanImages}, images: &off},
		{name: "images on with workspace", workspace: "ws", changed: []string{cleanImages}, images: &on, wantErr: "--images cleans a cache all workspaces share"},
		{name: "runtime on with workspace", workspace: "ws", changed: []string{cleanRuntime}, images: &on, wantErr: "--runtime cleans a cache all workspaces share"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			changed := func(flag string) bool { return slices.Contains(tt.changed, flag) }
			selected := map[string]*bool{cleanImages: tt.images, cleanRuntime: &on}
			err := checkSharedFlags(tt.workspace, changed, selected)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkSharedFlags: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkSharedFlags: want error %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}
