package imageref

import "testing"

func TestParse(t *testing.T) {
	tests := []struct {
		in         string
		pinned     bool
		wantErr    bool
		repository string
		tag        string
	}{
		{in: "registry.example.com/shop/api:main", repository: "registry.example.com/shop/api", tag: "main"},
		{in: "busybox", repository: "index.docker.io/library/busybox", tag: "latest"},
		{in: "redis:7", repository: "index.docker.io/library/redis", tag: "7"},
		{in: "ghcr.io/a/b:1.2@sha256:" + hex64, pinned: true},
		{in: "busybox@sha256:" + hex64, pinned: true},
		{in: "Not A Ref!", wantErr: true},
	}
	for _, tc := range tests {
		r, pinned, err := Parse(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%q: err = %v, wantErr %v", tc.in, err, tc.wantErr)
		}
		if pinned != tc.pinned {
			t.Errorf("%q: pinned = %v", tc.in, pinned)
		}
		if r.Repository != tc.repository || r.Tag != tc.tag {
			t.Errorf("%q: got %q:%q", tc.in, r.Repository, r.Tag)
		}
	}
}

const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestMatches(t *testing.T) {
	r, _, _ := Parse("registry.example.com/shop/api:main")
	for prefix, want := range map[string]bool{
		"registry.example.com":              true,
		"registry.example.com/":             true,
		"registry.example.com/shop":         true,
		"registry.example.com/shop/api":     true,
		"registry.example.com/find":         false, // not a whole segment
		"registry.example.com.evil.example": false,
		"":                                  false,
		"index.docker.io/library":           false,
		"registry.example.com/shop/api2":    false,
	} {
		if got := r.Matches(prefix); got != want {
			t.Errorf("Matches(%q) = %v, want %v", prefix, got, want)
		}
	}
}
