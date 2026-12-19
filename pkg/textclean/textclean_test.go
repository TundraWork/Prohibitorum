package textclean

import "testing"

func TestLine(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"plain", "Mozilla/5.0", 512, "Mozilla/5.0"},
		{"invalid byte", "Mozilla\xff", 512, "Mozilla�"},
		{"c0 and del", "Alice\x07\x1b[2K\x7f", 0, "Alice[2K"},
		{"c1", "a\u0085b\u009bc", 0, "abc"},
		{"cut on boundary", "ab中", 4, "ab"},
		{"cut exact", "abcdef", 3, "abc"},
		{"no limit", "abcdef", 0, "abcdef"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Line(tc.in, tc.max); got != tc.want {
				t.Fatalf("Line(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
}

func TestTerminal(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Alice", "Alice"},
		{"中文", "中文"},
		{"\x1b[1A\x1b[2K", `\x1b[1A\x1b[2K`},
		{"\x1b]52;c;YQ==\x07", `\x1b]52;c;YQ==\x07`},
		{"a\u009bb", `a\u009bb`},
		{"bad\xff", `bad\xff`},
	}
	for _, tc := range cases {
		if got := Terminal(tc.in); got != tc.want {
			t.Fatalf("Terminal(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
