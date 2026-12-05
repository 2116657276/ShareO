package handler

import (
	"testing"
)

func TestCookieSecure(t *testing.T) {
	for _, tc := range []struct {
		mode, setting string
		want          bool
	}{
		{"release", "", true},
		{"debug", "", false},
		{"release", "false", false},
		{"release", "0", false},
		{"debug", "true", true},
		{"debug", "1", true},
		{"release", "invalid", true},
	} {
		t.Setenv("SHAREO_COOKIE_SECURE", tc.setting)
		if got := cookieSecure(tc.mode); got != tc.want {
			t.Errorf("mode=%s setting=%q secure=%t, want %t", tc.mode, tc.setting, got, tc.want)
		}
	}
}
