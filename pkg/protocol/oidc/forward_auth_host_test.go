package oidc

import "testing"

func TestCanonicalForwardAuthHost(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"app.example.com", "app.example.com", true},
		{"App.EXAMPLE.com", "app.example.com", true},
		{"app.example.com.", "app.example.com", true},
		{"a-b.c1.example", "a-b.c1.example", true},
		{"app.example.com:443", "", false},
		{"https://app.example.com", "", false},
		{"app.example.com/x", "", false},
		{"localhost", "", false},
		{"", "", false},
		{"-app.example.com", "", false},
		{"app.example.com`) || Host(`other.example.com", "", false},
		{"app.example.com\n  evil:", "", false},
		{"app..example.com", "", false},
	} {
		got, ok := CanonicalForwardAuthHost(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("CanonicalForwardAuthHost(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestForwardAuthRequestHost(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"b.example.com", "b.example.com", true},
		{"B.EXAMPLE.COM", "b.example.com", true},
		{"b.example.com.", "b.example.com", true},
		{"b.example.com:443", "b.example.com", true},
		{"B.Example.com.:8443", "b.example.com", true},
		{"", "", false},
		{"b.example.com:443:1", "", false},
	} {
		got, ok := forwardAuthRequestHost(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("forwardAuthRequestHost(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
