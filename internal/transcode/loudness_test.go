package transcode

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// ebur128Summary is what ffmpeg 5/6 print at -v info when the ebur128 filter ends.
const ebur128Summary = `Input #0, flac, from 'song.flac':
  Duration: 00:03:12.00, start: 0.000000, bitrate: 900 kb/s
[Parsed_ebur128_0 @ 0x55d0c] Summary:

  Integrated loudness:
    I:         -9.4 LUFS
    Threshold: -19.6 LUFS

  Loudness range:
    LRA:         4.1 LU
    Threshold: -29.6 LUFS
    LRA low:   -12.0 LUFS
    LRA high:   -7.9 LUFS

  True peak:
    Peak:        0.8 dBFS
`

func TestLoudnessRunsEBUR128AndReadsItsSummary(t *testing.T) {
	var got []string
	f := FFmpeg{Bin: "ffmpeg", Exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
		got = append([]string{name}, args...)
		return []byte(ebur128Summary), nil
	}}
	lufs, peak, err := f.Loudness(context.Background(), "/music/song.flac")
	if err != nil || lufs != -9.4 || peak != 0.8 {
		t.Fatalf("lufs=%v peak=%v err=%v", lufs, peak, err)
	}
	cmd := strings.Join(got, " ")
	for _, want := range []string{"ffmpeg ", "-protocol_whitelist file", "-format_whitelist " + formats, "-i /music/song.flac",
		"-map 0:a:0", "ebur128=peak=true:framelog=verbose", "-f null -"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command %q lacks %q", cmd, want)
		}
	}

	f.Exec = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("bad file"), errors.New("exit 1")
	}
	if _, _, err := f.Loudness(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "bad file") {
		t.Errorf("failure: %v", err)
	}
}

func TestParseEBUR128(t *testing.T) {
	// Silence: -70 LUFS and a peak of -inf, which is clamped so it fits in JSON.
	lufs, peak, err := ParseEBUR128("  Integrated loudness:\n    I:         -70.0 LUFS\n  True peak:\n    Peak:       -inf dBFS\n")
	if err != nil || lufs != -70 || peak != -70 {
		t.Errorf("silence: %v %v %v", lufs, peak, err)
	}
	// Two summaries (one per filter instance): the last one counts.
	two := "    I: -20.0 LUFS\n    Peak: -3.0 dBFS\n    I: -12.5 LUFS\n    Peak: -0.5 dBFS\n"
	if lufs, peak, err := ParseEBUR128(two); err != nil || lufs != -12.5 || peak != -0.5 {
		t.Errorf("last summary: %v %v %v", lufs, peak, err)
	}
	for _, c := range []struct{ name, out string }{
		{"integrated loudness", "nothing useful"},
		{"true peak", "    I: -14.0 LUFS\n"},
		{"unreadable", "    I: lots LUFS\n    Peak: 1 dBFS\n"},
		{"unreadable", "    I: nan LUFS\n    Peak: 1 dBFS\n"},
		{"unreadable", "    I: -14 LUFS\n    Peak: inf dBFS\n"},
	} {
		if _, _, err := ParseEBUR128(c.out); err == nil || !strings.Contains(err.Error(), c.name) {
			t.Errorf("%q: %v", c.out, err)
		}
	}
}
