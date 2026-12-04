package telemetry

import "testing"

func TestUpdateChannel(t *testing.T) {
	cases := []struct {
		name, content, want string
	}{
		{"no file", "", "release"},
		{"prerelease", "prerelease\n", "prerelease"},
		{"anything else", "beta\n", "release"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.content != "" {
				write(t, root, updateChannelFile, tc.content)
			}
			if got := New(root).updateChannel(); got != tc.want {
				t.Fatalf("updateChannel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAutoUpdate(t *testing.T) {
	cases := []struct {
		name, content string
		want          any
	}{
		{"no file", "", false},
		{"on", `{"enabled":true,"window_start":"03:00"}`, true},
		{"off", `{"enabled":false}`, false},
		{"not json", "not json", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.content != "" {
				write(t, root, autoUpdateFile, tc.content)
			}
			if got := New(root).autoUpdate(); got != tc.want {
				t.Fatalf("autoUpdate() = %v, want %v", got, tc.want)
			}
		})
	}
}
