// Package textcut cuts a text to a limit the hub keeps or shows: to a number
// of characters, or to a number of bytes without splitting a character.
//
// It imports nothing of the project, so that every package can use it
// without an import cycle.
package textcut

import "unicode/utf8"

// Chars is s cut to its first n characters, or s itself when it has no more
// than n. A byte that does not start a valid character counts as one
// character of its own, and in a cut text it becomes U+FFFD. It is "" for n
// of 0 or less.
func Chars(s string, n int) string {
	if n <= 0 {
		return ""
	}
	chars := 0
	for i := range s {
		if chars == n {
			// Converting the kept prefix alone turns its invalid bytes into
			// U+FFFD without converting the whole text.
			return string([]rune(s[:i]))
		}
		chars++
	}
	return s
}

// Bytes is the longest prefix of s of at most n bytes that does not end
// inside a character, or s itself when it has no more than n bytes. A byte
// that does not start a valid character counts as one character of its own,
// so only a valid character is never split. It is "" for n of 0 or less.
func Bytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	if utf8.RuneStart(s[n]) {
		return s[:n]
	}
	// The byte at n continues a character only when one that starts at most
	// UTFMax-1 bytes before it is valid and reaches past n.
	for p := n - 1; p >= 0 && p > n-utf8.UTFMax; p-- {
		if utf8.RuneStart(s[p]) {
			if _, size := utf8.DecodeRuneInString(s[p:]); p+size > n {
				return s[:p]
			}
			break
		}
	}
	return s[:n]
}
