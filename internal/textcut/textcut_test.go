package textcut_test

import (
	"testing"

	"github.com/agent-fox-dev/parley/internal/textcut"
)

func TestChars_KeepsTheFirstNCharacters(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"shorter than n", "abc", 5, "abc"},
		{"exactly n", "abc", 3, "abc"},
		{"longer than n", "abcdef", 3, "abc"},
		{"multi-byte characters count once", "héllo wörld", 7, "héllo w"},
		{"a four-byte character counts once", "😀😀😀", 2, "😀😀"},
		{"empty", "", 3, ""},
		{"zero", "abc", 0, ""},
		{"negative", "abc", -1, ""},
		{"an invalid byte counts once and becomes U+FFFD when cut", "a\xffbc", 2, "a�"},
		{"an invalid byte is kept when nothing is cut", "a\xffb", 3, "a\xffb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := textcut.Chars(tc.in, tc.n); got != tc.want {
				t.Errorf("Chars(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}

func TestBytes_CutsAtACharacterBoundary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"shorter than n", "abc", 5, "abc"},
		{"exactly n", "abc", 3, "abc"},
		{"longer than n", "abcdef", 3, "abc"},
		{"a two-byte character across the limit", "aé", 2, "a"},
		{"a two-byte character ending on the limit", "aéz", 3, "aé"},
		{"a three-byte character across the limit", "a€", 3, "a"},
		{"a four-byte character across the limit", "a😀", 4, "a"},
		{"a four-byte character ending on the limit", "a😀z", 5, "a😀"},
		{"empty", "", 3, ""},
		{"zero", "abc", 0, ""},
		{"negative", "abc", -1, ""},
		{"a stray continuation byte counts as a character", "ab\x80\x80c", 3, "ab\x80"},
		{"an incomplete character is cut through", "a\xe2\x82bc", 2, "a\xe2"},
		{"an invalid byte is kept as it is", "a\xffbc", 3, "a\xffb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := textcut.Bytes(tc.in, tc.n); got != tc.want {
				t.Errorf("Bytes(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}
