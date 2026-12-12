package commands

import "testing"

func TestMaskURLUserinfo(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "with userinfo",
			in:   "https://user:pass@example.com/config.yaml",
			want: "https://user:***@example.com/config.yaml",
		},
		{
			name: "with userinfo and port",
			in:   "idps://client-id:client-secret@host:443/config",
			want: "idps://client-id:***@host:443/config",
		},
		{
			name: "without userinfo",
			in:   "https://example.com/config.yaml",
			want: "https://example.com/config.yaml",
		},
		{
			name: "file path",
			in:   "/tmp/.pipeline.yaml",
			want: "/tmp/.pipeline.yaml",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := maskURLUserinfo(tc.in); got != tc.want {
				t.Fatalf("maskURLUserinfo(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
