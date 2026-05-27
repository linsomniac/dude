// Platform-independent tests for resolveWalker + linuxWalkerAvailable.
// NO build tag: these tests compile and run on every GOOS so the
// non-linux branches (auto -> stdlib, linux -> error,
// linuxWalkerAvailable() == false) actually get exercised on the
// macos / windows CI runners (PHASE_4.md § 4.8 / § 11.3 macos build
// smoke).

package main

import (
	"runtime"
	"strings"
	"testing"
)

func TestWalkerAutoResolves(t *testing.T) {
	got, err := resolveWalker("auto")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	want := "stdlib"
	if runtime.GOOS == "linux" {
		want = "linux"
	}
	if got != want {
		t.Errorf("resolveWalker(auto) on %s = %q; want %q", runtime.GOOS, got, want)
	}
}

func TestWalkerStdlibAlways(t *testing.T) {
	got, err := resolveWalker("stdlib")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got != "stdlib" {
		t.Errorf("got %q; want stdlib", got)
	}
}

// TestWalkerLinuxResolves verifies both branches of the "linux" arm:
//   - on linux: returns "linux", nil
//   - on non-linux: returns "", error containing "only available on linux"
//
// runtime.GOOS does the routing — one of the two branches runs on every
// platform.
func TestWalkerLinuxResolves(t *testing.T) {
	got, err := resolveWalker("linux")
	if runtime.GOOS == "linux" {
		if err != nil {
			t.Fatalf("on linux: err = %v; want nil", err)
		}
		if got != "linux" {
			t.Errorf("on linux: got %q; want linux", got)
		}
		return
	}
	// Non-linux platforms — must reject with descriptive error.
	if err == nil {
		t.Fatal("err = nil; want platform-mismatch error on non-linux")
	}
	if !strings.Contains(err.Error(), "only available on linux") {
		t.Errorf("err = %v; want 'only available on linux'", err)
	}
}

// TestWalkerInvalidValue verifies the error format for an invalid
// --walker value (the runtime exercises the same code path as
// TestWalkerFlagInvalid in main_test.go, but without going through
// cobra / execute, so it works on every platform).
func TestWalkerInvalidValueDirect(t *testing.T) {
	_, err := resolveWalker("bogus")
	if err == nil {
		t.Fatal("err = nil; want invalid-walker error")
	}
	msg := err.Error()
	if !strings.Contains(msg, `invalid --walker="bogus"`) {
		t.Errorf("err missing invalid-walker prefix; got: %v", err)
	}
	if !strings.Contains(msg, "(want: auto|linux|stdlib)") {
		t.Errorf("err missing (want: auto|linux|stdlib) suffix; got: %v", err)
	}
}

func TestNewLinuxWalkerAvailability(t *testing.T) {
	want := runtime.GOOS == "linux"
	if linuxWalkerAvailable() != want {
		t.Errorf("linuxWalkerAvailable() = %v; want %v on %s", linuxWalkerAvailable(), want, runtime.GOOS)
	}
}
