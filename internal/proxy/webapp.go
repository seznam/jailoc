package proxy

import (
	"encoding/json"
	"net/http"
)

// WebApp names the web app behind a route. The proxy answers GET and HEAD of
// /manifest.json with a manifest of that name, after the route's login like
// any proxied path, and of /.jailoc/icon.png with Icon, also before login, so
// browsers title the tab and an installed app after it. The manifest keeps
// the upstream's relative start URL, fullscreen display and black colours.
type WebApp struct {
	Name string
	// Icon is a 512x512 PNG image.
	Icon []byte
	// IconPaths are the paths the upstream page links its own icons at, such
	// as its favicon. The proxy answers them with Icon after the route's login.
	IconPaths []string
}

const (
	manifestPath = "/manifest.json"
	appIconPath  = "/.jailoc/icon.png"
)

type manifestIcon struct {
	Src   string `json:"src"`
	Type  string `json:"type"`
	Sizes string `json:"sizes"`
}

type manifest struct {
	Name            string         `json:"name"`
	ShortName       string         `json:"short_name"`
	Display         string         `json:"display"`
	BackgroundColor string         `json:"background_color"`
	ThemeColor      string         `json:"theme_color"`
	Icons           []manifestIcon `json:"icons"`
	StartURL        string         `json:"start_url"`
}

func (a *WebApp) manifest() []byte {
	body, _ := json.Marshal(manifest{ // strings and slices of strings always marshal
		Name: a.Name, ShortName: a.Name, Display: "fullscreen",
		BackgroundColor: "#000000", ThemeColor: "#000000",
		Icons:    []manifestIcon{{Src: appIconPath, Type: "image/png", Sizes: "512x512"}},
		StartURL: ".",
	})
	return body
}

// serveAsset answers GET and HEAD with body; other methods get 405.
func serveAsset(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body) // the client may have gone away; there is nothing to recover
	}
}
