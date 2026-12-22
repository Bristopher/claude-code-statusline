package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const menuSid = "158a7a5b-995d-4cb9-86e8-4d059a69c789"

func writeMenuFile(t *testing.T, body string) string {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", menuFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestMenuLinkPointsAtThisChat(t *testing.T) {
	home := writeMenuFile(t, "http://127.0.0.1:7878/q/\r\n")
	got := menuLink(home, menuSid)
	if !strings.Contains(got, "\x1b]8;;http://127.0.0.1:7878/q/"+menuSid+"\x1b\\") {
		t.Fatalf("no link to the chat: %q", got)
	}
	if !strings.HasSuffix(got, "\x1b]8;;\x1b\\") {
		t.Fatalf("link not closed: %q", got)
	}
	if !strings.Contains(got, menuLabel) {
		t.Fatalf("no label: %q", got)
	}
}

func TestMenuLinkOnlyWhenTheDashboardOffersIt(t *testing.T) {
	if got := menuLink(t.TempDir(), menuSid); got != "" {
		t.Fatalf("link without the file: %q", got)
	}
	for _, body := range []string{"", "https://example.com/q/", "http://127.0.0.1.example.com/q/", "http://127.0.0.1:7878/q/\x1b]8;;x", "http://127.0.0.1:78 78/q/", "file:///C:/x"} {
		if got := menuLink(writeMenuFile(t, body), menuSid); got != "" {
			t.Fatalf("link from %q: %q", body, got)
		}
	}
	home := writeMenuFile(t, "http://127.0.0.1:7878/q/")
	for _, sid := range []string{"", "../x", "abc;rm", "158a7a5b"} {
		if got := menuLink(home, sid); got != "" {
			t.Fatalf("link for a bad id %q: %q", sid, got)
		}
	}
}

func TestLine3KeepsItsWidthWithTheMenu(t *testing.T) {
	link := menuLink(writeMenuFile(t, "http://127.0.0.1:7878/q/"), menuSid)
	for _, name := range []string{"", "My chat", strings.Repeat("long name ", 30)} {
		without := len([]rune(stripANSI(buildLine3(name, "12/14 9:37a", ansiGreen, 100, ""))))
		with := len([]rune(stripANSI(buildLine3(name, "12/14 9:37a", ansiGreen, 100, link))))
		if with != without || with > 100 {
			t.Fatalf("width changed for %q: %d then %d", name, without, with)
		}
	}
	if got := buildLine3("", "", "", 100, link); !strings.Contains(got, menuLabel) {
		t.Fatalf("the menu is missing without a name and a time: %q", got)
	}
	if buildLine3("", "", "", 100, "") != "" {
		t.Fatal("an empty line 3 must stay empty")
	}
}

// stripANSI drops color codes and OSC 8 link wrappers, leaving what takes up cells.
func stripANSI(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			out.WriteByte(s[i])
			i++
			continue
		}
		if strings.HasPrefix(s[i:], "\x1b]") {
			i += strings.Index(s[i:], "\x1b\\") + 2
			continue
		}
		i += strings.IndexByte(s[i:], 'm') + 1
	}
	return out.String()
}
