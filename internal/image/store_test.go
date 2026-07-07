package image

import "testing"

func TestSplitRef(t *testing.T) {
	cases := map[string][2]string{
		"alpine":      {"alpine", "latest"},
		"alpine:3.19": {"alpine", "3.19"},
		"my/app:v1":   {"my/app", "v1"},
		"busybox:":    {"busybox", ""},
	}
	for in, want := range cases {
		repo, tag := splitRef(in)
		if repo != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q, %q; want %q, %q", in, repo, tag, want[0], want[1])
		}
	}
}
