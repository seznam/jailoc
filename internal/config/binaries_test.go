package config

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// userInfoURL carries synthetic credentials, built so no literal URL holds them.
var userInfoURL = (&url.URL{Scheme: "https", User: url.UserPassword("user", "secret"), Host: "example.com", Path: "/tool"}).String()

const (
	hexA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	hexB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestBinariesTOML(t *testing.T) {
	t.Parallel()
	var w Workspace
	in := `binaries = [
  {url = "https://example.com/dl/tool", hash = "sha256:` + hexA + `"},
  {url = "https://example.com/dl/tool.tgz", hash = "sha256:` + hexB + `", name = "t", extract = "bin/tool"},
  {url = "", name = "old"},
]`
	if _, err := toml.Decode(in, &w); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []Binary{
		{URL: "https://example.com/dl/tool", Hash: "sha256:" + hexA},
		{URL: "https://example.com/dl/tool.tgz", Hash: "sha256:" + hexB, Name: "t", Extract: "bin/tool"},
		{Name: "old"},
	}
	if !slices.Equal(w.Binaries, want) {
		t.Fatalf("Binaries = %+v, want %+v", w.Binaries, want)
	}
	var d Defaults
	if _, err := toml.Decode("[[binaries]]\nurl = \"https://example.com/a\"\nhash = \"sha256:"+hexA+"\"\n", &d); err != nil {
		t.Fatalf("decode defaults: %v", err)
	}
	if len(d.Binaries) != 1 || d.Binaries[0].URL != "https://example.com/a" {
		t.Fatalf("defaults Binaries = %+v", d.Binaries)
	}
}

func TestResolveBinariesNames(t *testing.T) {
	t.Parallel()
	h := "sha256:" + hexA
	tests := []struct {
		name     string
		in       Binary
		wantName string
		wantHash string
		wantErr  string
	}{
		{name: "name from url basename", in: Binary{URL: "https://example.com/dl/tool", Hash: h}, wantName: "tool", wantHash: h},
		{name: "url query ignored for name", in: Binary{URL: "https://example.com/dl/tool?x=1", Hash: h}, wantName: "tool", wantHash: h},
		{name: "name from extract basename", in: Binary{URL: "https://example.com/dl/pkg.tgz", Hash: h, Extract: "pkg-1.0/bin/tool"}, wantName: "tool", wantHash: h},
		{name: "explicit name wins", in: Binary{URL: "https://example.com/dl/pkg.tgz", Hash: h, Name: "mytool", Extract: "bin/tool"}, wantName: "mytool", wantHash: h},
		{name: "prefixed uppercase hash normalized", in: Binary{URL: "https://example.com/tool", Hash: "sha256:" + strings.ToUpper(hexA)}, wantName: "tool", wantHash: h},
		{name: "dots dashes plus", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "tool-1.2_x+y"}, wantName: "tool-1.2_x+y", wantHash: h},

		{name: "http scheme", in: Binary{URL: "http://example.com/tool", Hash: h}, wantErr: "https"},
		{name: "file scheme", in: Binary{URL: "file:///tmp/tool", Hash: h}, wantErr: "https"},
		{name: "no scheme", in: Binary{URL: "example.com/tool", Hash: h}, wantErr: "https"},
		{name: "no host", in: Binary{URL: "https:///tool", Hash: h}, wantErr: "host"},
		{name: "userinfo", in: Binary{URL: userInfoURL, Hash: h}, wantErr: "user"},
		{name: "user only", in: Binary{URL: "https://user@example.com/tool", Hash: h}, wantErr: "user"},
		{name: "url with space", in: Binary{URL: "https://example.com/my tool", Hash: h}, wantErr: "url"},
		{name: "url without basename", in: Binary{URL: "https://example.com/dir/", Hash: h}, wantErr: "name"},
		{name: "url without path", in: Binary{URL: "https://example.com", Hash: h}, wantErr: "name"},
		{name: "bare hash", in: Binary{URL: "https://example.com/tool", Hash: hexA}, wantErr: `"sha256:"`},
		{name: "uppercase prefix", in: Binary{URL: "https://example.com/tool", Hash: "SHA256:" + hexA}, wantErr: "hash"},
		{name: "missing hash", in: Binary{URL: "https://example.com/tool"}, wantErr: "hash"},
		{name: "short hash", in: Binary{URL: "https://example.com/tool", Hash: "sha256:abcd"}, wantErr: "hash"},
		{name: "non hex hash", in: Binary{URL: "https://example.com/tool", Hash: "sha256:" + strings.Repeat("g", 64)}, wantErr: "hash"},
		{name: "other algorithm", in: Binary{URL: "https://example.com/tool", Hash: "sha512:" + hexA}, wantErr: "hash"},

		{name: "extract absolute", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "/bin/tool"}, wantErr: "extract"},
		{name: "extract parent", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "../tool"}, wantErr: "extract"},
		{name: "extract dotdot", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: ".."}, wantErr: "extract"},
		{name: "extract dot", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "."}, wantErr: "extract"},
		{name: "extract unclean inner", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "a/../tool"}, wantErr: "extract"},
		{name: "extract dot segment", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "./tool"}, wantErr: "extract"},
		{name: "extract double slash", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "a//tool"}, wantErr: "extract"},
		{name: "extract trailing slash", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "bin/"}, wantErr: "extract"},

		{name: "name with slash", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "a/b"}, wantErr: "name"},
		{name: "name dot", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "."}, wantErr: "name"},
		{name: "name dotdot", in: Binary{URL: "https://example.com/tool", Hash: h, Name: ".."}, wantErr: "name"},
		{name: "name hidden", in: Binary{URL: "https://example.com/tool", Hash: h, Name: ".tool"}, wantErr: "name"},
		{name: "name leading dash", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "-tool"}, wantErr: "name"},
		{name: "name with space", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "my tool"}, wantErr: "name"},
		{name: "name with backslash", in: Binary{URL: "https://example.com/tool", Hash: h, Name: `a\b`}, wantErr: "name"},
		{name: "name with newline", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "a\nb"}, wantErr: "name"},
		{name: "name too long", in: Binary{URL: "https://example.com/tool", Hash: h, Name: strings.Repeat("a", 256)}, wantErr: "name"},
		{name: "reserved xdg-open", in: Binary{URL: "https://example.com/tool", Hash: h, Name: "xdg-open"}, wantErr: "xdg-open"},
		{name: "reserved xdg-open from url", in: Binary{URL: "https://example.com/xdg-open", Hash: h}, wantErr: "xdg-open"},
		{name: "reserved xdg-open from extract", in: Binary{URL: "https://example.com/p.tgz", Hash: h, Extract: "bin/xdg-open"}, wantErr: "xdg-open"},
		{name: "unsafe name from url", in: Binary{URL: "https://example.com/%2e%2e", Hash: h}, wantErr: "name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveBinaries(nil, []Binary{tt.in})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveBinaries error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveBinaries: %v", err)
			}
			if len(got) != 1 || got[0].Name != tt.wantName || got[0].Hash != tt.wantHash || got[0].URL != tt.in.URL || got[0].Extract != tt.in.Extract {
				t.Fatalf("ResolveBinaries = %+v, want name %q hash %q", got, tt.wantName, tt.wantHash)
			}
		})
	}
}

func TestResolveBinariesMerge(t *testing.T) {
	t.Parallel()
	bin := func(name, hex string) Binary {
		return Binary{URL: "https://example.com/" + name, Hash: "sha256:" + hex}
	}
	named := func(url, name, hex string) Binary {
		return Binary{URL: url, Name: name, Hash: "sha256:" + hex}
	}
	tests := []struct {
		name     string
		defaults []Binary
		ws       []Binary
		want     []Binary
		wantErr  string
	}{
		{name: "none"},
		{name: "defaults only", defaults: []Binary{bin("a", hexA)}, want: []Binary{{URL: "https://example.com/a", Hash: "sha256:" + hexA, Name: "a"}}},
		{name: "workspace only", ws: []Binary{bin("b", hexB)}, want: []Binary{{URL: "https://example.com/b", Hash: "sha256:" + hexB, Name: "b"}}},
		{
			name:     "workspace adds after defaults",
			defaults: []Binary{bin("a", hexA)},
			ws:       []Binary{bin("b", hexB)},
			want: []Binary{
				{URL: "https://example.com/a", Hash: "sha256:" + hexA, Name: "a"},
				{URL: "https://example.com/b", Hash: "sha256:" + hexB, Name: "b"},
			},
		},
		{
			name:     "workspace overrides by name in place",
			defaults: []Binary{bin("a", hexA), bin("b", hexA)},
			ws:       []Binary{named("https://mirror.example.com/other", "a", hexB)},
			want: []Binary{
				{URL: "https://mirror.example.com/other", Hash: "sha256:" + hexB, Name: "a"},
				{URL: "https://example.com/b", Hash: "sha256:" + hexA, Name: "b"},
			},
		},
		{
			name:     "override matches derived name",
			defaults: []Binary{named("https://example.com/pkg.tgz", "tool", hexA)},
			ws:       []Binary{{URL: "https://example.com/p2.tgz", Extract: "x/tool", Hash: "sha256:" + hexB}},
			want:     []Binary{{URL: "https://example.com/p2.tgz", Extract: "x/tool", Hash: "sha256:" + hexB, Name: "tool"}},
		},
		{
			name:     "workspace removes a default",
			defaults: []Binary{bin("a", hexA), bin("b", hexA)},
			ws:       []Binary{{Name: "a"}},
			want:     []Binary{{URL: "https://example.com/b", Hash: "sha256:" + hexA, Name: "b"}},
		},
		{
			name:     "removal of unknown name is a no-op",
			defaults: []Binary{bin("a", hexA)},
			ws:       []Binary{{Name: "zzz"}},
			want:     []Binary{{URL: "https://example.com/a", Hash: "sha256:" + hexA, Name: "a"}},
		},
		{name: "removal in defaults", defaults: []Binary{{Name: "a"}}, wantErr: "url"},
		{name: "removal without name", ws: []Binary{{}}, wantErr: "url"},
		{name: "removal with hash", ws: []Binary{{Name: "a", Hash: "sha256:" + hexA}}, wantErr: "removal"},
		{name: "removal with extract", ws: []Binary{{Name: "a", Extract: "x/a"}}, wantErr: "removal"},
		{name: "removal with unsafe name", ws: []Binary{{Name: "a/b"}}, wantErr: "name"},
		{name: "duplicate in defaults", defaults: []Binary{bin("a", hexA), named("https://example.com/z", "a", hexB)}, wantErr: `duplicate binary name "a"`},
		{name: "duplicate in workspace", ws: []Binary{bin("a", hexA), named("https://example.com/z", "a", hexB)}, wantErr: `duplicate binary name "a"`},
		{name: "duplicate removal and add in workspace", ws: []Binary{bin("a", hexA), {Name: "a"}}, wantErr: `duplicate binary name "a"`},
		{name: "invalid default entry", defaults: []Binary{{URL: "http://example.com/a", Hash: hexA}}, wantErr: "https"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveBinaries(tt.defaults, tt.ws)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveBinaries error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveBinaries: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("ResolveBinaries = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestResolveBinariesDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	in := []Binary{{URL: "https://example.com/a", Hash: "sha256:" + strings.ToUpper(hexA)}}
	if _, err := ResolveBinaries(in, nil); err != nil {
		t.Fatalf("ResolveBinaries: %v", err)
	}
	if in[0].Hash != "sha256:"+strings.ToUpper(hexA) || in[0].Name != "" {
		t.Fatalf("input mutated: %+v", in[0])
	}
}

func TestBinariesValidation(t *testing.T) {
	const ws = "[workspaces.w]\npaths = [\"/home/u/p\"]\n"
	entry := `{url = "https://example.com/tool", hash = "sha256:` + hexA + `"}`
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "valid defaults and workspace", in: "[defaults]\nbinaries = [" + entry + "]\n" + ws + "binaries = [{url = \"https://example.com/o\", hash = \"sha256:" + hexB + "\"}]\n"},
		{name: "workspace removal", in: "[defaults]\nbinaries = [" + entry + "]\n" + ws + "binaries = [{url = \"\", name = \"tool\"}]\n"},
		{name: "defaults removal rejected", in: "[defaults]\nbinaries = [{url = \"\", name = \"tool\"}]\n" + ws, wantErr: "defaults: "},
		{name: "defaults http", in: "[defaults]\nbinaries = [{url = \"http://example.com/tool\", hash = \"sha256:" + hexA + "\"}]\n" + ws, wantErr: "defaults: "},
		{name: "defaults duplicate", in: "[defaults]\nbinaries = [" + entry + ", " + entry + "]\n" + ws, wantErr: "defaults: duplicate binary name"},
		{name: "workspace bad hash", in: ws + "binaries = [{url = \"https://example.com/tool\", hash = \"nope\"}]\n", wantErr: `workspace "w": `},
		{name: "workspace duplicate", in: ws + "binaries = [" + entry + ", " + entry + "]\n", wantErr: `workspace "w": duplicate binary name`},
		{name: "workspace reserved name", in: ws + "binaries = [{url = \"https://example.com/tool\", hash = \"sha256:" + hexA + "\", name = \"xdg-open\"}]\n", wantErr: "xdg-open"},
		{name: "same name in defaults and workspace is an override", in: "[defaults]\nbinaries = [" + entry + "]\n" + ws + "binaries = [" + entry + "]\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var cfg Config
			if _, err := toml.Decode(tt.in, &cfg); err != nil {
				t.Fatalf("decode: %v", err)
			}
			err := Validate(&cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestBinaryErrorsDoNotEchoURL(t *testing.T) {
	t.Parallel()
	h := "sha256:" + hexA
	signed := url.UserPassword("user", "secret")
	withCreds := (&url.URL{Scheme: "https", User: signed, Host: "example.com", Path: "/tool", RawQuery: "sig=secret"}).String()
	tests := []struct {
		name string
		in   Binary
	}{
		{name: "http scheme", in: Binary{URL: "http://example.com/tool?sig=secret", Hash: h}},
		{name: "no host", in: Binary{URL: "https:///tool?sig=secret", Hash: h}},
		{name: "userinfo", in: Binary{URL: withCreds, Hash: h}},
		{name: "unparsable", in: Binary{URL: "https://example.com:badport/tool?sig=secret", Hash: h}},
		{name: "whitespace", in: Binary{URL: "https://example.com/a b?sig=secret", Hash: h}},
		{name: "no file name", in: Binary{URL: "https://example.com/dir/?sig=secret", Hash: h}},
		{name: "bad hash", in: Binary{URL: "https://example.com/tool?sig=secret", Hash: "nope"}},
		{name: "bad extract", in: Binary{URL: "https://example.com/p.tgz?sig=secret", Hash: h, Extract: "../x"}},
		{name: "derived unsafe name", in: Binary{URL: "https://example.com/.secret?sig=secret", Hash: h}},
		{name: "derived reserved name", in: Binary{URL: "https://example.com/xdg-open?sig=secret", Hash: h}},
		{name: "duplicate", in: Binary{URL: "https://example.com/tool?sig=secret", Hash: h}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			list := []Binary{tt.in}
			if tt.name == "duplicate" {
				list = append(list, tt.in)
			}
			_, err := ResolveBinaries(nil, list)
			if err == nil {
				t.Fatal("ResolveBinaries succeeded")
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "example.com") {
				t.Fatalf("error echoes the url: %v", err)
			}
		})
	}
}
