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
	got, err := resolveWalker("auto", false)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	want := "stdlib"
	if runtime.GOOS == "linux" {
		want = "linux"
	}
	if got != want {
		t.Errorf("resolveWalker(auto, false) on %s = %q; want %q", runtime.GOOS, got, want)
	}
}

func TestWalkerStdlibAlways(t *testing.T) {
	got, err := resolveWalker("stdlib", false)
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
	got, err := resolveWalker("linux", false)
	if runtime.GOOS == "linux" {
		if err != nil {
			t.Fatalf("on linux: err = %v; want nil", err)
		}
		if got != "linux" {
			t.Errorf("on linux: got %q; want linux", got)
		}
		return
	}
	if err == nil {
		t.Fatal("err = nil; want platform-mismatch error on non-linux")
	}
	if !strings.Contains(err.Error(), "only available on linux") {
		t.Errorf("err = %v; want 'only available on linux'", err)
	}
}

// TestWalkerUringResolves covers all (--walker, --io-uring) cases for
// the "uring" walker name across (linux+uring, linux-only, non-linux)
// platforms. runtime.GOOS + uringWalkerAvailable() route which arm
// fires.
//
// PHASE_5.md § 4.14 contract:
//   - --walker=uring on non-linux → reject ("only available on linux").
//   - --walker=uring on linux without -tags=uring → reject
//     ("rebuild with -tags=uring").
//   - --walker=uring on linux+uring → "uring".
//   - --io-uring with --walker=auto on linux+uring → "uring".
//   - --io-uring with --walker=linux on linux+uring → "uring".
//   - --io-uring with --walker=stdlib (any GOOS) → reject (incoherent).
func TestWalkerUringResolves(t *testing.T) {
	got, err := resolveWalker("uring", false)
	switch {
	case runtime.GOOS != "linux":
		if err == nil {
			t.Fatal("err = nil; want platform-mismatch error on non-linux")
		}
		if !strings.Contains(err.Error(), "only available on linux") {
			t.Errorf("non-linux err = %v; want 'only available on linux'", err)
		}
	case !uringWalkerAvailable():
		if err == nil {
			t.Fatal("err = nil; want uring-not-built-in error")
		}
		if !strings.Contains(err.Error(), "rebuild with -tags=uring") {
			t.Errorf("no-tag err = %v; want 'rebuild with -tags=uring'", err)
		}
	default:
		if err != nil {
			t.Fatalf("linux+uring: err = %v; want nil", err)
		}
		if got != "uring" {
			t.Errorf("linux+uring: got %q; want uring", got)
		}
	}
}

func TestWalkerIoUringNormalizesAutoAndLinux(t *testing.T) {
	cases := []struct {
		name string
	}{{"auto"}, {"linux"}, {"uring"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveWalker(tc.name, true)
			switch {
			case runtime.GOOS != "linux":
				if err == nil {
					t.Fatalf("non-linux: err = nil; want error for --io-uring with --walker=%s", tc.name)
				}
				if !strings.Contains(err.Error(), "only available on linux") {
					t.Errorf("non-linux err = %v", err)
				}
			case !uringWalkerAvailable():
				if err == nil {
					t.Fatal("err = nil; want uring-not-built-in error")
				}
				if !strings.Contains(err.Error(), "rebuild with -tags=uring") {
					t.Errorf("no-tag err = %v", err)
				}
			default:
				if err != nil {
					t.Fatalf("linux+uring: err = %v; want nil", err)
				}
				if got != "uring" {
					t.Errorf("linux+uring: got %q; want uring", got)
				}
			}
		})
	}
}

func TestWalkerIoUringRejectsStdlib(t *testing.T) {
	_, err := resolveWalker("stdlib", true)
	if err == nil {
		t.Fatal("err = nil; want incoherent-combo error")
	}
	if !strings.Contains(err.Error(), "--io-uring requires the linux/uring walker, not --walker=stdlib") {
		t.Errorf("err = %v; want incoherent-combo prefix", err)
	}
}

func TestWalkerIoUringInvalidName(t *testing.T) {
	// --io-uring with an unrecognized --walker= value falls through
	// to the invalid-name branch, matching the no-io-uring behavior.
	_, err := resolveWalker("bogus", true)
	if err == nil {
		t.Fatal("err = nil; want invalid-walker error")
	}
	if !strings.Contains(err.Error(), `invalid --walker="bogus"`) {
		t.Errorf("err missing invalid-walker prefix: %v", err)
	}
}

func TestUringWalkerAvailability(t *testing.T) {
	if got := uringWalkerAvailable(); runtime.GOOS != "linux" && got {
		t.Errorf("uringWalkerAvailable() = true on %s; want false", runtime.GOOS)
	}
	// The combined (linux, uring-tag) case is verified by running
	// tests with -tags=uring; this assertion only catches the
	// non-linux regression, which is enough at the unit level.
}

// TestWalkerInvalidValue verifies the error format for an invalid
// --walker value (the runtime exercises the same code path as
// TestWalkerFlagInvalid in main_test.go, but without going through
// cobra / execute, so it works on every platform).
func TestWalkerInvalidValueDirect(t *testing.T) {
	_, err := resolveWalker("bogus", false)
	if err == nil {
		t.Fatal("err = nil; want invalid-walker error")
	}
	msg := err.Error()
	if !strings.Contains(msg, `invalid --walker="bogus"`) {
		t.Errorf("err missing invalid-walker prefix; got: %v", err)
	}
	if !strings.Contains(msg, "(want: auto|linux|stdlib|uring)") {
		t.Errorf("err missing (want: auto|linux|stdlib|uring) suffix; got: %v", err)
	}
}

func TestNewLinuxWalkerAvailability(t *testing.T) {
	want := runtime.GOOS == "linux"
	if linuxWalkerAvailable() != want {
		t.Errorf("linuxWalkerAvailable() = %v; want %v on %s", linuxWalkerAvailable(), want, runtime.GOOS)
	}
}
