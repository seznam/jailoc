//go:build linux

package vm

import "testing"

func TestStatStartTime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		stat    string
		want    string
		wantErr bool
	}{
		{"plain", "42 (sleep) S 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 987654 1000 100 18446744073709551615", "987654", false},
		{"name with spaces and parentheses", "42 (a) b (c) S 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 555 1000 100 1", "555", false},
		{"no name", "42 S 1", "", true},
		{"too few fields", "42 (x) S 1 2", "", true},
		{"start time not a number", "42 (x) S 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 abc 1000 100 1", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := statStartTime([]byte(tt.stat))
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("statStartTime() = %q, %v; want %q (error %v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
