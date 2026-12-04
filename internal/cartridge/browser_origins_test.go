package cartridge

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"slop-cannon/internal/config"
)

func TestBrowser_AllowedOrigins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	b := Browser{
		Command: config.DefaultBrowserCommand(),
		Origin:  "http://127.0.0.1:43117",
		AllowedOrigins: []string{
			"https://staging.example.org",
			"https://api.example.org:8443",
			"https://staging.example.org", // duplicate is deduped
		},
		ScreenshotDir: filepath.Join(dir, "shots"),
		Viewports:     []string{"1280x800"},
		ConfigDir:     dir,
	}

	require.NoError(t, b.Validate())

	bypass, err := b.ProxyBypass()
	require.NoError(t, err)
	assert.Equal(t, "<-loopback>,127.0.0.1:43117,staging.example.org:443,api.example.org:8443", bypass)

	args, err := b.ServerArgs()
	require.NoError(t, err)
	assert.Contains(t, args, "http://127.0.0.1:43117;https://staging.example.org;https://api.example.org:8443")

	// Production HTTPS walk with no loopback Origin.
	prod := Browser{
		Command:        config.DefaultBrowserCommand(),
		AllowedOrigins: []string{"https://site.example.org", "https://media.example.org"},
		ScreenshotDir:  filepath.Join(dir, "shots"),
		Viewports:      []string{"1280x800"},
		ConfigDir:      dir,
	}
	require.NoError(t, prod.Validate())
	bypass, err = prod.ProxyBypass()
	require.NoError(t, err)
	assert.Equal(t, "<-loopback>,site.example.org:443,media.example.org:443", bypass)
}

func TestBrowser_AllowedOriginsValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bad := []string{
		"ftp://example.org",
		"https://example.org/path",
		"https://example.org?q=1",
		"https://user:pass@example.org",
		"https://*.example.org",
		"https://a.example.org;https://b.example.org",
		"https://example.org:0",
		"https://example.org:99999",
		"",
	}
	for _, origin := range bad {
		b := Browser{
			Command:        config.DefaultBrowserCommand(),
			AllowedOrigins: []string{origin},
			ScreenshotDir:  filepath.Join(dir, "shots"),
			Viewports:      []string{"1280x800"},
			ConfigDir:      dir,
		}
		assert.Error(t, b.Validate(), "origin %q should be rejected", origin)
	}
}
