package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/agent"
)

func TestResolvePyPI(t *testing.T) {
	t.Parallel()

	pinned := agent.PyPI{Package: "pkg", Extras: []string{"a"}, Python: "3.12", Setup: "true", Version: "1.0.0", Uploaded: "2026-01-01T00:00:00Z"}
	override := func(version, uploaded string) agent.PyPI {
		p := pinned
		p.Version, p.Uploaded = version, uploaded
		return p
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pkg/2.0.0/json":
			_, _ = w.Write([]byte(`{"urls":[
				{"upload_time_iso_8601":"2026-02-01T10:00:05.123456Z"},
				{"upload_time_iso_8601":"2026-02-01T10:00:09.5Z"},
				{"upload_time_iso_8601":"2026-02-01T09:59:59Z"}]}`))
		case "/pkg/3.0.0/json":
			_, _ = w.Write([]byte(`{"urls":[]}`))
		case "/pkg/4.0.0/json":
			_, _ = w.Write([]byte(`{"urls":[{"upload_time_iso_8601":"yesterday"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	tests := []struct {
		version string
		want    agent.PyPI
		wantErr string
	}{
		{version: "1.0.0", want: pinned},
		{version: "2.0.0", want: override("2.0.0", "2026-02-01T10:00:10Z")},
		{version: "3.0.0", wantErr: "has no files on PyPI"},
		{version: "4.0.0", wantErr: `upload time "yesterday"`},
		{version: "9.9.9", wantErr: "unexpected status 404"},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			t.Parallel()
			got, err := resolvePyPI(context.Background(), ts.URL, "pkg", pinned, tt.version)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolvePyPI() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolvePyPI() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("resolvePyPI() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
