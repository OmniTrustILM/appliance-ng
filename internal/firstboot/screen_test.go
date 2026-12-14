package firstboot

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

const clearScreen = "\x1b[H\x1b[2J"

// controlSequence matches the colour and palette sequences of the screen.
var controlSequence = regexp.MustCompile(`\x1b\[[0-9;]*[HJm]|\x1b\]P[0-9a-f]{7}`)

var longFingerprint = strings.Repeat("AB:", 31) + "AB"

func setupLines() []string {
	return []string{
		"OmniTrust ILM Appliance v1.2.3",
		"Open https://10.0.2.15:8443/appliance/setup/",
		"Certificate SHA-256 " + longFingerprint,
		"Setup code ABCDE-FGHJK",
	}
}

func assertFits(t *testing.T, screen string, width int) {
	t.Helper()
	for _, line := range strings.Split(screen, "\n") {
		line = controlSequence.ReplaceAllString(line, "")
		if n := utf8.RuneCountInString(line); n > width {
			t.Errorf("line of %d columns, want at most %d: %q", n, width, line)
		}
	}
}

func TestRenderScreenSetup(t *testing.T) {
	screen := renderScreen(80, "v1.2.3", "ilm.appliance.internal", "10.0.2.15", StateSetup, setupLines())

	if !strings.HasPrefix(screen, clearScreen+brandPalette) {
		t.Errorf("screen does not start with the clear sequence and the brand palette: %q", screen[:20])
	}
	if !strings.Contains(screen, resetColour) {
		t.Error("the logo colour is not reset")
	}
	for _, want := range []string{
		"OmniTrust ILM Appliance v1.2.3\n",
		"Open https://10.0.2.15:8443/appliance/setup/\n",
		"Setup code ABCDE-FGHJK\n",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("screen lacks %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "State:") || strings.Contains(screen, "ilm.appliance.internal") {
		t.Errorf("setup screen shows the ready lines:\n%s", screen)
	}
	if n := strings.Count(screen, "ILM Appliance v1.2.3"); n != 1 {
		t.Errorf("version shown %d times, want once:\n%s", n, screen)
	}
	assertFits(t, screen, 80)
}

func TestRenderScreenWrapsALongFingerprint(t *testing.T) {
	screen := renderScreen(80, "v1", "h", "10.0.2.15", StateSetup, setupLines())
	if got := strings.ReplaceAll(strings.ReplaceAll(screen, "\n", ""), " ", ""); !strings.Contains(got, longFingerprint) {
		t.Errorf("wrapping lost part of the fingerprint:\n%s", screen)
	}
	assertFits(t, screen, 80)
}

func TestRenderScreenLogoFitsTheConsole(t *testing.T) {
	screen := renderScreen(80, "v1", "h", "10.0.2.15", StateReady, nil)
	logo, _, _ := strings.Cut(strings.TrimPrefix(screen, clearScreen), resetColour)
	rows := strings.Split(controlSequence.ReplaceAllString(logo, ""), "\n")
	if len(rows) > 8 {
		t.Errorf("logo has %d lines, want at most 8", len(rows))
	}
	for _, row := range rows {
		// The 80th column would wrap on the console.
		if utf8.RuneCountInString(row) > 79 {
			t.Errorf("logo row of %d columns, want at most 79", utf8.RuneCountInString(row))
		}
	}
}

func TestRenderLogoDrawsHalfBlocksInTheBrandColours(t *testing.T) {
	first, _, _ := strings.Cut(renderLogo(), "\n")
	want := brandPalette + "   " + brandBlue + "\u2584\u2584\u2588\u2588\u2588\u2588\u2588\u2584\u2584" + strings.Repeat(" ", 67)
	if first != want {
		t.Errorf("first logo row:\n got %q\nwant %q", first, want)
	}
	if !strings.Contains(renderLogo(), brandGrey+"\u2588") {
		t.Error("the logo has no grey")
	}
	if !strings.HasSuffix(renderLogo(), resetColour) {
		t.Error("the logo colour is not reset")
	}
}

func TestLogoPixels(t *testing.T) {
	if len(logo)%2 != 0 {
		t.Fatalf("logo has %d pixel rows, want an even number", len(logo))
	}
	for y, row := range logo {
		if len(row) != len(logo[0]) {
			t.Errorf("logo row %d has %d pixels, want %d", y, len(row), len(logo[0]))
		}
		if strings.Trim(row, " bg") != "" {
			t.Errorf("logo row %d holds a pixel other than b, g or a space: %q", y, row)
		}
	}
	for y := 0; y < len(logo); y += 2 {
		for x := range len(logo[y]) {
			if top, bottom := logo[y][x], logo[y+1][x]; top != ' ' && bottom != ' ' && top != bottom {
				t.Errorf("cell at line %d, column %d holds two colours", y/2, x)
			}
		}
	}
}

func TestHalfBlock(t *testing.T) {
	for _, tc := range []struct {
		top, bottom byte
		char        string
		colour      byte
	}{
		{' ', ' ', " ", ' '},
		{'b', ' ', "\u2580", 'b'},
		{' ', 'g', "\u2584", 'g'},
		{'g', 'g', "\u2588", 'g'},
	} {
		if char, colour := halfBlock(tc.top, tc.bottom); char != tc.char || colour != tc.colour {
			t.Errorf("halfBlock(%q, %q) = %q, %q, want %q, %q", tc.top, tc.bottom, char, colour, tc.char, tc.colour)
		}
	}
}

func TestRenderScreenReady(t *testing.T) {
	screen := renderScreen(80, "v1.2.3", "ilm.appliance.internal", "10.0.2.15", StateReady, nil)

	for _, want := range []string{
		clearScreen,
		"ILM Appliance v1.2.3\n",
		"https://ilm.appliance.internal (node 10.0.2.15)\n",
		"State: ready\n",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("screen lacks %q:\n%s", want, screen)
		}
	}
	for _, unwanted := range []string{"Open https://", "Setup code", "Certificate"} {
		if strings.Contains(screen, unwanted) {
			t.Errorf("ready screen shows %q:\n%s", unwanted, screen)
		}
	}
	assertFits(t, screen, 80)
}

func TestRenderScreenUnknownNodeAddress(t *testing.T) {
	screen := renderScreen(80, "v1", "h", "", StateWaitingForAddress, nil)
	if !strings.Contains(screen, "(node unknown)") || !strings.Contains(screen, "State: waiting-for-address") {
		t.Errorf("screen:\n%s", screen)
	}
}
