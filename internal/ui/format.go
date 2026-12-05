package ui

import (
	"regexp"
	"strings"
)

func TruncRunes(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

var reANSI = regexp.MustCompile("\x1b\\[[0-9;]*m")

func StripANSI(s string) string { return reANSI.ReplaceAllString(s, "") }
