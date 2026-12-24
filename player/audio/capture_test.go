package audio

import "testing"

func TestCaptureOptionsAppNameDefault(t *testing.T) {
	t.Parallel()
	if got := (CaptureOptions{}).appName(); got != "amcore" {
		t.Fatalf("empty AppName=%q, want amcore", got)
	}
	if got := (CaptureOptions{AppName: "  AMDL  "}).appName(); got != "AMDL" {
		t.Fatalf("trimmed AppName=%q, want AMDL", got)
	}
}
