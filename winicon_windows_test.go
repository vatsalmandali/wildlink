//go:build windows

package main

import "testing"

func TestTheAppWindowIsRecognisedWithAnUnreadCountInItsTitle(t *testing.T) {
	for title, want := range map[string]bool{
		"Wild Link":                          true,
		"(1) Wild Link":                      true,
		"(5) Wild Link":                      true,
		"(128) Wild Link":                    true,
		"(99+) Wild Link":                    true,
		"":                                   false,
		"Wild Link - Microsoft Edge":         false,
		"Download Wild Link":                 false,
		"Download Wild Link - Google Chrome": false,
		"() Wild Link":                       false,
		"(+) Wild Link":                      false,
		"(new) Wild Link":                    false,
		"(3) Wild Link ":                     false,
		"x (3) Wild Link":                    false,
		"(3)Wild Link":                       false,
	} {
		if got := isAppWindowTitle(title); got != want {
			t.Errorf("isAppWindowTitle(%q) = %v, want %v", title, got, want)
		}
	}
}
