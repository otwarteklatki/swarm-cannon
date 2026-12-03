package tui_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/tui"
)

// TestStewardRoleHasItsOwnColourAndGlyph pins the two channels an agent card
// tells roles apart by: every role, the UX steward among them, has a glyph
// no other role has and a colour no other role has at any colour depth.
func TestStewardRoleHasItsOwnColourAndGlyph(t *testing.T) {
	t.Parallel()

	require.Equal(t, tui.PadGlyph("●"), tui.RoleGlyph(domain.RoleSteward))

	glyphs := map[string]domain.Role{}
	for _, r := range domain.Roles() {
		g := tui.RoleGlyph(r)
		require.NotEqualf(t, tui.PadGlyph(tui.UnknownGlyph), g, "%s has no glyph", r)
		prev, dup := glyphs[g]
		require.Falsef(t, dup, "%s and %s share the glyph %q", prev, r, g)
		glyphs[g] = r
	}

	// The palette entry carries all three depths, so one theme answers for
	// every profile.
	th := tui.ThemeFor(tui.Profiles()[0])
	type depth struct {
		name string
		seen map[string]domain.Role
		of   func(tui.Color) string
	}
	depths := []depth{
		{"24-bit", map[string]domain.Role{}, func(c tui.Color) string { return c.TrueColor }},
		{"256-colour", map[string]domain.Role{}, func(c tui.Color) string { return c.ANSI256 }},
		{"16-colour", map[string]domain.Role{}, func(c tui.Color) string { return c.ANSI }},
	}
	for _, r := range domain.Roles() {
		c := th.RoleColor(r)
		require.NotEqualf(t, tui.ColorMuted, c, "%s has no colour", r)
		for _, d := range depths {
			v := d.of(c)
			require.NotEmptyf(t, v, "%s has no %s colour", r, d.name)
			prev, dup := d.seen[v]
			require.Falsef(t, dup, "%s and %s share the %s colour %s", prev, r, d.name, v)
			d.seen[v] = r
		}
	}
}
