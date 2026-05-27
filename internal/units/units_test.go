package units

import "testing"

func TestFormatIEC(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1024 * 1024, "1.0 MiB"},
		{1024 * 1024 * 1024, "1.0 GiB"},
		{1024 * 1024 * 1024 * 1024, "1.0 TiB"},
		{12 * 1024 * 1024 * 1024, "12.0 GiB"},
		{12_300_000_000, "11.5 GiB"}, // 11.456... GiB rounds to 11.5
		{-1024, "-1.0 KiB"},
	}
	for _, tc := range cases {
		if got := Format(tc.n, 0); got != tc.want {
			t.Errorf("Format(%d, 0) = %q; want %q", tc.n, got, tc.want)
		}
	}
}

func TestFormatPad(t *testing.T) {
	if got := Format(1024, 10); got != "   1.0 KiB" {
		t.Errorf("Format(1024, 10) = %q; want %q", got, "   1.0 KiB")
	}
	if got := Format(1024, -1); got != "1.0 KiB" {
		t.Errorf("Format(1024, -1) = %q; want %q (no pad)", got, "1.0 KiB")
	}
}

func TestBytes(t *testing.T) {
	cases := []struct {
		n    int64
		w    int
		want string
	}{
		{0, 0, "0"},
		{1024, 0, "1024"},
		{1024, 8, "    1024"},
		{-100, 0, "-100"},
	}
	for _, tc := range cases {
		if got := Bytes(tc.n, tc.w); got != tc.want {
			t.Errorf("Bytes(%d, %d) = %q; want %q", tc.n, tc.w, got, tc.want)
		}
	}
}
