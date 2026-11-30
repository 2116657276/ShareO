package handler

import (
	"testing"

	"github.com/gin-gonic/gin"
)

func TestCookieSecure(t *testing.T) {
	previous := gin.Mode()
	t.Cleanup(func() { gin.SetMode(previous) })
	for _, tc := range []struct {
		mode, setting string
		want          bool
	}{
		{gin.ReleaseMode, "", true},
		{gin.DebugMode, "", false},
		{gin.ReleaseMode, "false", false},
		{gin.ReleaseMode, "0", false},
		{gin.DebugMode, "true", true},
		{gin.DebugMode, "1", true},
		{gin.ReleaseMode, "invalid", true},
	} {
		t.Setenv("SHAREO_COOKIE_SECURE", tc.setting)
		gin.SetMode(tc.mode)
		if got := cookieSecure(); got != tc.want {
			t.Errorf("mode=%s setting=%q secure=%t, want %t", tc.mode, tc.setting, got, tc.want)
		}
	}
}
