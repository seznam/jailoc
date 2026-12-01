package embed_test

import (
	"strings"
	"testing"

	jailocembed "github.com/seznam/jailoc/internal/embed"
)

func TestDockerfileEmbedded(t *testing.T) {
	t.Parallel()
	if !strings.Contains(string(jailocembed.Dockerfile()), "FROM") {
		t.Fatal("Dockerfile() does not contain FROM")
	}
}

func TestDockerLayerEmbedded(t *testing.T) {
	t.Parallel()
	if !strings.Contains(string(jailocembed.DockerLayer()), "AS docker") {
		t.Fatal("DockerLayer() does not contain the docker stage")
	}
}

func TestDesktopLayerEmbedded(t *testing.T) {
	t.Parallel()
	layer := string(jailocembed.DesktopLayer())
	for _, want := range []string{
		"xvfb", "openbox", "dbus-x11", "xterm", "fonts-dejavu-core", "x11-utils", "x11-xserver-utils", "xauth",
		"apt-get", "Debian or Ubuntu", "selkies-project/selkies/releases/download/2.2.1/selkies-2.2.1-${distro}-${arch}.deb",
	} {
		if !strings.Contains(layer, want) {
			t.Errorf("DesktopLayer() does not contain %q", want)
		}
	}
	// The Selkies package of every supported distribution and architecture is
	// pinned by checksum.
	for pin, sha := range map[string]string{
		"debianbookworm-amd64": "c4f3330e9774afd8975a812df4f701cd3cf5f58c7481dfbe12b4cbda49f3a753",
		"debianbookworm-arm64": "dfa4517d5eef9ae10105360af58ca7d1c65a72c09e704554542a6e13013ab7e5",
		"debiantrixie-amd64":   "c59c3e5a528778d80f09daa552faae9b0c0cfae853c3ebbb380d8e6a850eb43d",
		"debiantrixie-arm64":   "f5b422b470a05360e1f908b14f945c31f65c43e53bee43e4b0aceb887a334a0d",
		"ubuntu24.04-amd64":    "4bc87969acf45951fbf6148b9d7e23717df58411e5a47d361b99b78842caaa8c",
		"ubuntu24.04-arm64":    "dd9564100900cbbd2fe8cd7695c0a211a8c6abc32f2932c15dcfd631ac382dec",
		"ubuntu26.04-amd64":    "69e0f7412c6b8eb34d1b1df916a3f870219595ad47600343077d44d6e0430490",
		"ubuntu26.04-arm64":    "58597d56ea399208b29f6e1ca4f643654582488b11b507aefbb56dce1b481091",
	} {
		if want := pin + ") sha=" + sha + " ;;"; !strings.Contains(layer, want) {
			t.Errorf("DesktopLayer() does not contain the pin %q", want)
		}
	}
	for _, unwanted := range []string{"firefox", "chromium", "snap", "tigervnc", "novnc", "websockify"} {
		if strings.Contains(strings.ToLower(layer), unwanted) {
			t.Errorf("DesktopLayer() contains %q", unwanted)
		}
	}
	if strings.Contains(layer, "FROM") {
		t.Error("DesktopLayer() must be a RUN fragment without FROM")
	}
}

func TestTUIPluginEmbedded(t *testing.T) {
	t.Parallel()
	if len(jailocembed.TUIPluginOpenCode1JS()) == 0 || len(jailocembed.TUIPluginOpenCode2JS()) == 0 || len(jailocembed.TUIPluginJSON()) == 0 {
		t.Fatal("TUI plugin assets are empty")
	}
}
