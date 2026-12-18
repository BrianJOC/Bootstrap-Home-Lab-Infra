package main

import "testing"

func TestTargetOverrideAddress(t *testing.T) {
	const saved = "10.0.2.15"
	for _, tc := range []struct {
		from, to string
		headless bool
		want     string
	}{
		{"127.0.0.1:2222", "127.0.0.1:2223", false, saved},
		{"lab.test", "lab.test:2223", false, saved},
		{"old.test:22", "new.test:2223", false, ""},
		{"old.test:22", "192.0.2.2", false, ""},
		{"old.test", "new.test", true, saved},
	} {
		rc := completeRCm()
		rc.TargetHost, rc.BootstrapServerIP = tc.from, saved
		overrideTarget(rc, tc.to, tc.headless)
		if rc.TargetHost != tc.to || rc.BootstrapServerIP != tc.want {
			t.Errorf("%s to %s (headless %t): got %s with IP %q, want IP %q",
				tc.from, tc.to, tc.headless, rc.TargetHost, rc.BootstrapServerIP, tc.want)
		}
	}
}
