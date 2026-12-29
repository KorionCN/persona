package hub

import (
	"testing"
	"time"
)

func TestLinkRoutingDeviceWritePolicy(t *testing.T) {
	own := principal{ID: "dev-1", Role: roleFull, registeredDevice: true}
	cases := []struct {
		name string
		p    principal
		want bool
	}{
		{"own full device", own, true},
		{"master token has no device id", principal{Role: roleFull}, false},
		{"pairing code", principal{ID: "pair_x", Role: roleFull, PairHash: "h"}, false},
		{"extension token", principal{ID: "ext", Role: roleExtension, Extension: "ext-id"}, false},
		{"read only", principal{ID: "ro", Role: roleReadOnly, registeredDevice: true}, false},
		{"scoped", principal{ID: "sc", Role: roleScoped, registeredDevice: true}, false},
		{"answer only", principal{ID: "an", Role: roleAnswer, registeredDevice: true}, false},
		{"link credential", principal{ID: "link", Role: roleLink, registeredDevice: true, Machine: "m1"}, false},
	}
	for _, tc := range cases {
		if got := userDeviceWrite(tc.p); got != tc.want {
			t.Errorf("%s: userDeviceWrite=%v want %v", tc.name, got, tc.want)
		}
	}
}

func TestLinkOpenLimiterWindow(t *testing.T) {
	l := newLinkOpenLimiter()
	now := time.Unix(1_700_000_000, 0)
	for i := 0; i < linkOpenRatePerMinute; i++ {
		if !l.allow("dev|m1", now) {
			t.Fatalf("request %d should be allowed", i)
		}
	}
	if l.allow("dev|m1", now) {
		t.Fatal("next request should be limited")
	}
	// A different machine/device has its own bucket.
	if !l.allow("dev|m2", now) {
		t.Fatal("other machine bucket must be independent")
	}
	// After the window slides, the bucket resets.
	if !l.allow("dev|m1", now.Add(time.Minute+time.Second)) {
		t.Fatal("window should reset after a minute")
	}
}
