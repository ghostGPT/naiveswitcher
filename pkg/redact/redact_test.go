package redact

import (
	"strings"
	"testing"
)

func TestServerHidesCredentialsAndDomain(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:secret@gia.edcshanghai.com:443": "gia.e***.com",
		"https://user:secret@ojp.wall.zgc.io":         "ojp.w***.z***.io",
		"https://u:p@1.2.3.4:8443":                    "1.2.*.*:8443",
		"https://localhost":                           "l***",
		"::bad":                                       "***",
	} {
		if got := Server(in); got != want {
			t.Errorf("Server(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestServerIDIsStableAndOpaque(t *testing.T) {
	a := ServerID("https://user:secret@gia.edcshanghai.com:443")
	if a != ServerID("https://user:secret@gia.edcshanghai.com:443") || a == ServerID("https://user:other@gia.edcshanghai.com:443") {
		t.Fatal("IDs must be stable and distinguish servers")
	}
	if strings.Contains(a, "gia") || len(a) != 12 {
		t.Fatalf("unexpected id %q", a)
	}
}

func TestTextRedactsLogLines(t *testing.T) {
	Register("https://user:secret@gia.edcshanghai.com:443", "https://u:p@sub.gia.edcshanghai.com")
	got := Text(`Fastest: https://user:secret@gia.edcshanghai.com:443; Get "https://sub.gia.edcshanghai.com/x": EOF`)
	for _, leaked := range []string{"secret", "user:", "edcshanghai"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("leaked %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "https://***@gia.e***.com:443") || !strings.Contains(got, "sub.g***.e***.com") {
		t.Fatalf("unexpected redaction %q", got)
	}
}

func TestTextRedactsSubscriptionURL(t *testing.T) {
	sub := "https://www.edcshanghai.com/api/subscribe-link/uid/authkey/naive"
	Register("https://u:p@www.edcshanghai.com")
	RegisterSecret(sub, "<subscription>")
	got := Text(`Error updating subscription: Get "` + sub + `": timeout`)
	if got != `Error updating subscription: Get "<subscription>": timeout` {
		t.Fatalf("got %q", got)
	}
}

func TestPinnedCertificateNameIsMasked(t *testing.T) {
	Register("https://u:p@[::1]:443?peer=node.private.example")
	if strings.Contains(Text("node.private.example"), "private") {
		t.Fatal("pinned hostname was not masked")
	}
}

func TestLiteralIPv6LabelIsMaskedAndDistinct(t *testing.T) {
	a, b := Server("https://[2001:db8::1]"), Server("https://[2001:db8::2]")
	if a == b || !strings.Contains(a, "IPv6 #") || strings.Contains(a, "db8") || strings.Contains(b, "2001:") {
		t.Fatalf("bad IPv6 labels: %q, %q", a, b)
	}
}
