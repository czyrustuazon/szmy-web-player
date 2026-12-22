package api

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"masterplayer/internal/loudness"
	"masterplayer/internal/sniff"
	"masterplayer/internal/store"
)

// withLoudness gives the test server a loudness service whose fake meter fails on b.mp3.
// It does not run the worker: call start for that.
func withLoudness(t *testing.T, e *env) (start func()) {
	t.Helper()
	measure := func(_ context.Context, abs string, _ sniff.Kind) (loudness.Level, error) {
		if filepath.Base(abs) == "b.mp3" {
			return loudness.Level{}, errors.New("unreadable")
		}
		return loudness.Level{LUFS: -9.5, Peak: 0.4}, nil
	}
	svc, err := loudness.Open(filepath.Join(e.data, "loudness.json"), measure, e.srv.Lib.Kind, loudness.Options{})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Loud = svc
	var once sync.Once
	return func() {
		once.Do(func() {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { svc.Run(ctx); close(done) }()
			t.Cleanup(func() { cancel(); <-done })
		})
	}
}

func waitStatus(t *testing.T, e *env, url string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := e.do("GET", url, nil, nil)
		if rec.Code == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still %d %s", url, rec.Code, rec.Body)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestLoudnessWithoutFFmpeg(t *testing.T) {
	e := newEnv(t, true, false)
	var sess map[string]any
	decode(t, e.do("GET", "/api/session", nil, nil), &sess)
	if sess["loudness"] != false {
		t.Errorf("session: %v", sess)
	}
	rec := e.do("GET", "/api/meta?p=a.mp3", nil, nil)
	if strings.Contains(rec.Body.String(), "loudness") {
		t.Errorf("meta without a service: %s", rec.Body)
	}
	rec = e.do("GET", "/api/loudness?p=a.mp3", nil, nil)
	wantStatus(t, rec, 404)
	if !strings.Contains(rec.Body.String(), "ffmpeg") {
		t.Errorf("why: %s", rec.Body)
	}
}

func TestLoudnessIsQueuedThenServed(t *testing.T) {
	e := newEnv(t, true, false)
	start := withLoudness(t, e)
	var sess map[string]any
	decode(t, e.do("GET", "/api/session", nil, nil), &sess)
	if sess["loudness"] != true {
		t.Errorf("session: %v", sess)
	}

	// Asking about a track that is not measured yet queues it.
	var m metaResp
	decode(t, e.do("GET", "/api/meta?p=a.mp3", nil, nil), &m)
	if m.Loudness != nil {
		t.Fatalf("not measured yet: %+v", m.Loudness)
	}
	wantStatus(t, e.do("GET", "/api/loudness?p=a.mp3", nil, nil), 202)
	start()
	waitStatus(t, e, "/api/loudness?p=a.mp3", 200)
	var lv loudness.Level
	decode(t, e.do("GET", "/api/loudness?p=./a.mp3", nil, nil), &lv)
	if lv != (loudness.Level{LUFS: -9.5, Peak: 0.4}) {
		t.Errorf("level: %+v", lv)
	}
	decode(t, e.do("GET", "/api/meta?p=a.mp3", nil, nil), &m)
	if m.Loudness == nil || *m.Loudness != lv {
		t.Errorf("meta: %+v", m.Loudness)
	}

	// Prefetching the next track measures it ahead of time; one ffmpeg cannot read is a 404.
	wantStatus(t, e.do("POST", "/api/prefetch", map[string]string{"path": "sub/c.mp3"}, nil), 202)
	waitStatus(t, e, "/api/loudness?p=sub/c.mp3", 200)
	wantStatus(t, e.do("POST", "/api/prefetch", map[string]string{"path": "b.mp3"}, nil), 202)
	waitStatus(t, e, "/api/loudness?p=b.mp3", 404)
	m = metaResp{} // an omitted field would not clear the last track's level
	decode(t, e.do("GET", "/api/meta?p=b.mp3", nil, nil), &m)
	if m.Loudness != nil {
		t.Errorf("failed file: %+v", m.Loudness)
	}
	wantStatus(t, e.do("POST", "/api/prefetch", map[string]string{"path": "nope.mp3"}, nil), 202)

	wantStatus(t, e.do("GET", "/api/loudness?p=notes.txt", nil, nil), 415)
	wantStatus(t, e.do("GET", "/api/loudness?p=missing.mp3", nil, nil), 404)
}

func TestSettingsLeftOutKeepTheirValue(t *testing.T) {
	e := newEnv(t, false, false)
	var s store.Settings
	decode(t, e.do("GET", "/api/settings", nil, nil), &s)
	if s.EvenVolume != "standard" {
		t.Fatalf("default: %q", s.EvenVolume)
	}
	decode(t, e.do("PUT", "/api/settings", map[string]any{"normalize": "quiet", "volume": 0.5}, nil), &s)
	if s.EvenVolume != "quiet" || s.Volume != 0.5 {
		t.Fatalf("set: %+v", s)
	}
	// An older app that does not know the setting leaves it alone.
	decode(t, e.do("PUT", "/api/settings", map[string]any{"volume": 0.7, "repeat": "all"}, nil), &s)
	if s.EvenVolume != "quiet" || s.Volume != 0.7 || s.Repeat != "all" {
		t.Fatalf("partial: %+v", s)
	}
}
