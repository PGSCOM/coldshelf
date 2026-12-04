package label_test

import (
	"bytes"
	"encoding/xml"
	"strings"
	"testing"

	"github.com/CAOShurong/coldshelf/internal/catalog"
	"github.com/CAOShurong/coldshelf/internal/label"
)

func TestSVGIsValidAndEscaped(t *testing.T) {
	t.Parallel()
	value, err := label.SVG(catalog.Drive{ID: "drv_123", Name: `Photos & "Work"`, Location: "Shelf <B>"}, false)
	if err != nil {
		t.Fatal(err)
	}
	decoder := xml.NewDecoder(bytes.NewReader(value))
	for {
		if _, err := decoder.Token(); err != nil {
			if strings.Contains(err.Error(), "EOF") {
				break
			}
			t.Fatalf("invalid XML: %v", err)
		}
	}
	text := string(value)
	if !strings.Contains(text, "ColdShelf") || !strings.Contains(text, "&amp;") || strings.Contains(text, "Shelf <B>") {
		t.Fatalf("label did not escape content")
	}
}

func TestFindURLAndSVG(t *testing.T) {
	t.Parallel()
	if got, want := label.FindURL("drv_1&x"), "https://pgscom.github.io/QRRadar/?qr=coldshelf%3Adrive%3Adrv_1%26x"; got != want {
		t.Fatalf("FindURL = %q, want %q", got, want)
	}
	value, err := label.FindSVG("drv_123")
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(value, new(struct{})); err != nil || !strings.Contains(string(value), "<rect") {
		t.Fatalf("finder SVG invalid: %v", err)
	}
}

func TestSVGInSpanish(t *testing.T) {
	t.Parallel()
	value, err := label.SVG(catalog.Drive{ID: "drv_123", Name: "Fotos"}, true)
	if err != nil {
		t.Fatal(err)
	}
	text := string(value)
	if !strings.Contains(text, "Ubicación: ") || !strings.Contains(text, "Aún sin escanear") || strings.Contains(text, "Location") {
		t.Fatalf("label is not in Spanish: %s", text)
	}
}
