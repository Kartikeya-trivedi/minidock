package cli

import "testing"

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"512": 512,
		"1k":  1 << 10,
		"64m": 64 << 20,
		"1g":  1 << 30,
	}
	for in, want := range cases {
		got, err := parseSize(in)
		if err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseSize("notasize"); err == nil {
		t.Errorf("parseSize(\"notasize\") should have failed")
	}
}
