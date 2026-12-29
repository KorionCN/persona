package linkurl

import (
	"context"
	"errors"
	"net"
	"testing"
)

type fakeResolver struct {
	ips []net.IPAddr
	err error
}

func (f fakeResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return f.ips, f.err
}

func ip(s string) net.IPAddr { return net.IPAddr{IP: net.ParseIP(s)} }

func TestValidateAcceptsPublicHTTP(t *testing.T) {
	for _, raw := range []string{
		"https://example.com/a?b=1#c",
		"http://example.com:8080/path",
		"HTTPS://Example.COM/",
		"https://93.184.216.34:443/", // public IPv4 literal
	} {
		d, err := Validate(raw, false, WithResolver(fakeResolver{err: errors.New("no dns")}))
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if d.classification != ClassPublic {
			t.Fatalf("%q: classification=%v", raw, d.classification)
		}
		if d.host == "" {
			t.Fatalf("%q: empty host", raw)
		}
	}
}

func TestValidateRejectsUnsafeSchemesAndCharacters(t *testing.T) {
	bad := []string{
		"file:///etc/passwd",
		"smb://host/share",
		"javascript:alert(1)",
		"data:text/html,<script>",
		"ftp://example.com",
		"https://user:pass@example.com/",
		"https://user@example.com/",
		"https://example.com/a b",
		"https://example.com/a\tb",
		"https://example.com/a\nb",
		"https://example.com\\@evil.com/",
		"https://",
		"not a url",
		"",
		"https://example.com:99999/",
		"https://example.com:abc/",
	}
	for _, raw := range bad {
		if _, err := Validate(raw, true, WithResolver(fakeResolver{})); !errors.Is(err, ErrInvalidURL) {
			t.Fatalf("%q: want ErrInvalidURL, got %v", raw, err)
		}
	}
}

func TestValidateLength(t *testing.T) {
	long := "https://example.com/" + string(make([]byte, MaxURLLength))
	if _, err := Validate(long, false); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("want invalid for overlong URL, got %v", err)
	}
}

func TestMetadataAlwaysBlocked(t *testing.T) {
	for _, raw := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://169.254.169.254:8080/",
		"http://[fd00:ec2::254]/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://metadata.azure.com/metadata/instance",
		"http://100.100.100.200/latest/meta-data/",
		"http://169.254.42.42/latest/meta-data/", // Scaleway
	} {
		_, err := Validate(raw, true) // explicit private opt-in must not unlock metadata
		if !errors.Is(err, ErrMetadataBlocked) {
			t.Fatalf("%q: want metadata block even with allowPrivate, got %v", raw, err)
		}
	}
}

func TestPrivateNetworkRequiresConsent(t *testing.T) {
	private := []string{
		"http://127.0.0.1:3000/",
		"http://localhost:3000/",
		"http://10.0.0.5/",
		"http://172.16.0.1/",
		"http://192.168.1.1/",
		"http://169.254.1.1/",
		"http://[fe80::1]/",
		"http://[::1]/",
	}
	for _, raw := range private {
		if _, err := Validate(raw, false); !errors.Is(err, ErrPrivateBlocked) {
			t.Fatalf("%q: want private block by default, got %v", raw, err)
		}
		d, err := Validate(raw, true)
		if err != nil || d.classification != ClassPrivate {
			t.Fatalf("%q: explicit consent should allow, got %v %v", raw, d, err)
		}
	}
}

func TestUnspecifiedULALinkLocalAndMulticastBlocked(t *testing.T) {
	private := []string{
		"http://0.0.0.0/",          // unspecified IPv4
		"http://[::]/",             // unspecified IPv6
		"http://[fd12::1]/",        // IPv6 unique-local (fc00::/7)
		"http://224.0.0.1/",        // IPv4 multicast
		"http://[ff02::1]/",        // IPv6 link-local multicast
		"http://239.255.255.255/",  // IPv4 admin-scoped multicast
	}
	for _, raw := range private {
		if _, err := Validate(raw, false); !errors.Is(err, ErrPrivateBlocked) {
			t.Fatalf("%q: want private block by default, got %v", raw, err)
		}
		d, err := Validate(raw, true)
		if err != nil || d.classification != ClassPrivate {
			t.Fatalf("%q: explicit consent should allow, got %v %v", raw, d, err)
		}
	}
}

func TestDNSResolutionClassification(t *testing.T) {
	// A public name that resolves to a private address is treated as private (SSRF/DNS rebinding).
	r := fakeResolver{ips: []net.IPAddr{ip("10.1.2.3")}}
	if _, err := Validate("https://rebind.example/", false, WithResolver(r)); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("want private block for rebinding name, got %v", err)
	}
	d, err := Validate("https://rebind.example/", true, WithResolver(r))
	if err != nil || !d.resolvedPrivate {
		t.Fatalf("consent should allow and mark resolved private, got %v %v", d, err)
	}

	// A name resolving to metadata is hard-blocked even with consent.
	m := fakeResolver{ips: []net.IPAddr{ip("169.254.169.254")}}
	if _, err := Validate("http://metadata.example/", true, WithResolver(m)); !errors.Is(err, ErrMetadataBlocked) {
		t.Fatalf("want metadata block via DNS, got %v", err)
	}

	// A name resolving publicly is public.
	pub := fakeResolver{ips: []net.IPAddr{ip("93.184.216.34")}}
	if d, err := Validate("https://example.com/", false, WithResolver(pub)); err != nil || d.classification != ClassPublic {
		t.Fatalf("want public, got %v %v", d, err)
	}
}

func TestAuditHostOmitsSecrets(t *testing.T) {
	d, err := Validate("https://example.com:8443/path?q=1#frag", false, WithResolver(fakeResolver{err: errors.New("x")}))
	if err != nil {
		t.Fatal(err)
	}
	audit := d.AuditHost()
	if audit["host"] != "example.com" || audit["port"] != "8443" {
		t.Fatalf("unexpected audit %v", audit)
	}
	for k := range audit {
		if k == "error" || k == "query" || k == "fragment" {
			t.Fatalf("audit leaked %s", k)
		}
	}
}

func TestNonCanonicalAndZoneIPsRejected(t *testing.T) {
	bad := []string{
		"http://169.254.169.254./",
		"http://127.0.0.1./",
		"http://2130706433/",
		"http://0177.0.0.1/",
		"http://0x7f000001/",
		"http://0x7f.0.0.1/",
		"http://127.1/",
		"http://[fe80::1%eth0]/",
		"http://[fe80::1%25eth0]/",
	}
	for _, raw := range bad {
		if _, err := Validate(raw, true); !errors.Is(err, ErrInvalidURL) {
			t.Fatalf("%q: want ErrInvalidURL, got %v", raw, err)
		}
	}
}

func TestCGNATAndTencentMetadata(t *testing.T) {
	if _, err := Validate("http://100.64.0.1/", false); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("CGNAT default blocked: %v", err)
	}
	d, err := Validate("http://100.64.0.1/", true)
	if err != nil || d.classification != ClassPrivate {
		t.Fatalf("CGNAT explicit allow: %v %v", d, err)
	}
	for _, raw := range []string{
		"http://169.254.0.23/latest/meta-data/",
		"http://metadata.tencentyun.com/latest/meta-data/",
	} {
		if _, err := Validate(raw, true); !errors.Is(err, ErrMetadataBlocked) {
			t.Fatalf("%q metadata hard block even with consent: %v", raw, err)
		}
	}
}
