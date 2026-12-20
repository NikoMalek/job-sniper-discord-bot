package hiddenlink

import "testing"

func TestEncodeDecodeRoundTrip(t *testing.T) {
	url := "https://cl.linkedin.com/jobs/view/123?a=1&b=(x)"
	got, ok := Decode("texto previo…" + Encode(url))
	if !ok || got != url {
		t.Fatalf("Decode() = %q, %v", got, ok)
	}
	if _, ok := Decode("sin link"); ok {
		t.Fatal("Decode() should fail without a hidden link")
	}
}

func TestDecodeLegacyMaskedLinks(t *testing.T) {
	const url = "https://example.com/job/old"
	tests := []struct {
		name  string
		label string
	}{
		{name: "zero-width-space", label: "\u200b"},
		{name: "braille-blank", label: "\u2800"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := Decode("texto previo [" + test.label + "](" + url + ")")
			if !ok || got != url {
				t.Fatalf("Decode() = %q, %v; want %q, true", got, ok, url)
			}
		})
	}
}

func TestDecodeRejectsNonHTTPInvisiblePayload(t *testing.T) {
	if got, ok := Decode(Encode("not-a-url")); ok {
		t.Fatalf("Decode() = %q, true; want false", got)
	}
}
