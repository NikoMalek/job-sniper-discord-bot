package hiddenlink

import "testing"

func TestEncodeDecodeRoundTrip(t *testing.T) {
	url := "https://cl.linkedin.com/jobs/view/123?a=1&b=(x)"
	got, ok := Decode("texto previo…" + Encode(url))
	if !ok || got != "https://cl.linkedin.com/jobs/view/123?a=1&b=%28x%29" {
		t.Fatalf("Decode() = %q, %v", got, ok)
	}
	if _, ok := Decode("sin link"); ok {
		t.Fatal("Decode() should fail without a hidden link")
	}
}
