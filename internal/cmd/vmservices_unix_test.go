//go:build darwin || linux

package cmd

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
)

func TestGuestServices(t *testing.T) {
	t.Parallel()
	if got := guestServices(nil); got != nil {
		t.Errorf("guestServices(nil) = %v, want nil", got)
	}
	in := []config.Service{{Name: "orca", Command: []string{"orca-ide", "serve"}}}
	got := guestServices(in)
	want := []guest.Service{{Name: "orca", Argv: []string{"orca-ide", "serve"}}}
	if !slices.EqualFunc(got, want, sameGuestService) {
		t.Fatalf("guestServices = %+v, want %+v", got, want)
	}
	// The guest configuration does not share the command with the config.
	in[0].Command[0] = "changed"
	if got[0].Argv[0] != "orca-ide" {
		t.Error("guestServices shares the command slice with the configuration")
	}
}

func TestSameGuestService(t *testing.T) {
	t.Parallel()
	a := guest.Service{Name: "a", Argv: []string{"x", "y"}}
	tests := []struct {
		b    guest.Service
		want bool
	}{
		{guest.Service{Name: "a", Argv: []string{"x", "y"}}, true},
		{guest.Service{Name: "b", Argv: []string{"x", "y"}}, false},
		{guest.Service{Name: "a", Argv: []string{"x"}}, false},
	}
	for _, tt := range tests {
		if got := sameGuestService(a, tt.b); got != tt.want {
			t.Errorf("sameGuestService(%v, %v) = %v, want %v", a, tt.b, got, tt.want)
		}
	}
}

func TestReloadedGuestServices(t *testing.T) {
	t.Parallel()
	running := guest.Config{Services: []guest.Service{{Name: "old", Argv: []string{"old"}}}}
	want := guest.Config{Services: []guest.Service{{Name: "orca", Argv: []string{"orca-serve"}}}}
	got := reloadedGuest(running, want, nil, true)
	if !slices.EqualFunc(got.Services, want.Services, sameGuestService) {
		t.Fatalf("reloaded services = %+v, want %+v", got.Services, want.Services)
	}
	if got := reloadedGuest(running, guest.Config{}, nil, true); len(got.Services) != 0 {
		t.Fatalf("reloaded services = %+v, want none once the configuration drops them", got.Services)
	}
}

func TestRestartOnlyChangesServices(t *testing.T) {
	t.Parallel()
	orca := []guest.Service{{Name: "orca", Argv: []string{"orca-serve"}}}
	for _, tt := range []struct {
		name     string
		protocol int
		running  []guest.Service
		want     []guest.Service
		changes  []string
	}{
		{"unchanged", guest.Protocol, orca, orca, nil},
		{"added on a current guest", guest.Protocol, nil, orca, nil},
		{"unchanged on an older guest", servicesGuestProtocol - 1, nil, nil, []string{"the jailoc guest (jailoc was upgraded)"}},
		{"added on an older guest", servicesGuestProtocol - 1, nil, orca, []string{"services", "the jailoc guest (jailoc was upgraded)"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			running := vm.Spec{Agent: "opencode", GuestProtocol: tt.protocol, Guest: &guest.Config{Services: tt.running}}
			want := vm.Spec{Agent: "opencode", GuestProtocol: guest.Protocol, Guest: &guest.Config{Services: tt.want}}
			if got := restartOnlyChanges(running, want); !slices.Equal(got, tt.changes) {
				t.Errorf("restartOnlyChanges = %v, want %v", got, tt.changes)
			}
		})
	}
}

// TestReloadServicesEncoding checks that a reload removing the last service
// reaches the guest as an empty list, not as an absent field.
func TestReloadServicesEncoding(t *testing.T) {
	t.Parallel()
	orca := []guest.Service{{Name: "orca", Argv: []string{"orca-serve"}}}
	for _, tt := range []struct {
		name string
		g    guest.Config
		want []guest.Service
	}{
		{"none", guest.Config{}, []guest.Service{}},
		{"some", guest.Config{Services: orca}, orca},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data, err := json.Marshal(guest.Reload{Services: reloadServices(tt.g)})
			if err != nil {
				t.Fatal(err)
			}
			var got guest.Reload
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Services == nil {
				t.Fatalf("decoded Services is nil (unchanged) from %s, want %v", data, tt.want)
			}
			if !slices.EqualFunc(*got.Services, tt.want, sameGuestService) {
				t.Fatalf("decoded Services = %v, want %v", *got.Services, tt.want)
			}
		})
	}
}
