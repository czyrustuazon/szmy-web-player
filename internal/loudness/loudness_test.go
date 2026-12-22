package loudness

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"masterplayer/internal/sniff"
)

// lib is a fake library: files under root, every one of them audio of kind MP3 unless named *.brstm.
type lib struct {
	t    *testing.T
	root string

	mu       sync.Mutex
	measured []string
	fail     map[string]error
	result   map[string]Level
	block    chan struct{} // when set, measure waits on it (or on ctx)
	entered  int           // measurements started
	errs     []string
}

func newLib(t *testing.T, files ...string) *lib {
	t.Helper()
	l := &lib{t: t, root: t.TempDir(), fail: map[string]error{}, result: map[string]Level{}}
	for _, f := range files {
		l.write(f, "audio")
	}
	return l
}

func (l *lib) write(rel, data string) {
	l.t.Helper()
	p := filepath.Join(l.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lib) resolve(rel string) (sniff.Kind, string, error) {
	if strings.HasPrefix(rel, "ghost") { // resolves, but the file is not there
		return sniff.MP3, filepath.Join(l.root, rel), nil
	}
	abs := filepath.Join(l.root, rel)
	if _, err := os.Stat(abs); err != nil {
		return sniff.Unknown, "", err
	}
	if strings.HasSuffix(rel, ".brstm") {
		return sniff.VGM, abs, nil
	}
	return sniff.MP3, abs, nil
}

func (l *lib) measure(ctx context.Context, abs string, _ sniff.Kind) (Level, error) {
	rel, _ := filepath.Rel(l.root, abs)
	rel = filepath.ToSlash(rel)
	l.mu.Lock()
	block := l.block
	l.entered++
	l.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return Level{}, ctx.Err()
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.measured = append(l.measured, rel)
	if err := l.fail[rel]; err != nil {
		return Level{}, err
	}
	if lv, ok := l.result[rel]; ok {
		return lv, nil
	}
	return Level{LUFS: -10, Peak: -1}, nil
}

func (l *lib) onError(rel string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, rel+": "+err.Error())
}

func (l *lib) started() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.entered
}

func (l *lib) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.measured)
}

func (l *lib) open(t *testing.T, dbPath string, list func() []string) *Service {
	t.Helper()
	s, err := Open(dbPath, l.measure, l.resolve, Options{List: list, OnError: l.onError, Rescan: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// run starts s.Run and returns a function that stops it and waits for it to return.
func run(s *Service) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func TestSweepMeasuresEverythingOnceAndRemembersIt(t *testing.T) {
	l := newLib(t, "a.mp3", "b.mp3", "sub/c.mp3")
	l.result["b.mp3"] = Level{LUFS: -20.5, Peak: -6}
	db := filepath.Join(t.TempDir(), "data", "loudness.json")
	list := func() []string { return []string{"a.mp3", "b.mp3", "sub/c.mp3", "missing.mp3"} }
	s := l.open(t, db, list)
	stop := run(s)
	eventually(t, "the sweep", func() bool { _, err := os.Stat(db); return l.count() == 3 && err == nil })
	stop()

	if lv, ok := s.Get("b.mp3", filepath.Join(l.root, "b.mp3")); !ok || lv != (Level{LUFS: -20.5, Peak: -6}) {
		t.Errorf("b.mp3: %v %v", lv, ok)
	}
	// A restart reads the saved results back and measures nothing again.
	s2 := l.open(t, db, list)
	if lv, ok := s2.Get("b.mp3", filepath.Join(l.root, "b.mp3")); !ok || lv.LUFS != -20.5 {
		t.Fatalf("after reopening: %v %v", lv, ok)
	}
	stop = run(s2)
	time.Sleep(20 * time.Millisecond)
	stop()
	if l.count() != 3 {
		t.Errorf("measured again: %v", l.measured)
	}

	// A replaced file is measured again, and a deleted one is forgotten by the next sweep.
	time.Sleep(5 * time.Millisecond)
	l.write("a.mp3", "a longer version")
	if _, ok := s2.Get("a.mp3", filepath.Join(l.root, "a.mp3")); ok {
		t.Error("a changed file kept its old level")
	}
	os.Remove(filepath.Join(l.root, "sub", "c.mp3"))
	stop = run(s2)
	eventually(t, "the re-measure", func() bool { return l.count() == 4 })
	stop()
	s3 := l.open(t, db, nil)
	if _, ok := s3.db["sub/c.mp3"]; ok {
		t.Error("a deleted file is still in the saved results")
	}
	if _, ok := s3.Get("a.mp3", filepath.Join(l.root, "a.mp3")); !ok {
		t.Error("the re-measured file was not saved")
	}
	if _, ok := s3.Get("a.mp3", filepath.Join(l.root, "nope.mp3")); ok {
		t.Error("Get of a file that is not there")
	}
}

func TestQueuedTracksGoAheadOfTheSweep(t *testing.T) {
	l := newLib(t, "1.mp3", "2.mp3", "3.mp3", "wanted.mp3")
	l.block = make(chan struct{})
	s := l.open(t, filepath.Join(t.TempDir(), "l.json"), func() []string { return []string{"1.mp3", "2.mp3", "3.mp3"} })
	stop := run(s)
	defer stop()
	eventually(t, "1.mp3 to start", func() bool { return l.started() == 1 })
	s.Enqueue("wanted.mp3")
	s.Enqueue("wanted.mp3") // asked twice, measured once
	close(l.block)          // "1.mp3" was already being measured
	eventually(t, "everything", func() bool { return l.count() == 4 })
	l.mu.Lock()
	got := strings.Join(l.measured, " ")
	l.mu.Unlock()
	if got != "1.mp3 wanted.mp3 2.mp3 3.mp3" {
		t.Errorf("order: %s", got)
	}

	// While idle, a request is measured straight away.
	l.write("late.mp3", "x")
	s.Enqueue("late.mp3")
	eventually(t, "the idle request", func() bool { return l.count() == 5 })
}

func TestEnqueueNeverBlocks(t *testing.T) {
	l := newLib(t)
	s := l.open(t, filepath.Join(t.TempDir(), "l.json"), nil)
	for i := 0; i < cap(s.jobs)+10; i++ {
		s.Enqueue(string(rune('a'+i%26)) + strings.Repeat("x", i)) // nothing runs, so the queue fills
	}
	if len(s.jobs) != cap(s.jobs) || len(s.queued) != cap(s.jobs) {
		t.Errorf("jobs=%d queued=%d", len(s.jobs), len(s.queued))
	}
}

func TestFailuresAreLoggedAndNotRetriedUntilTheFileChanges(t *testing.T) {
	l := newLib(t, "bad.mp3", "nan.mp3")
	l.fail["bad.mp3"] = errors.New("corrupt")
	l.result["nan.mp3"] = Level{LUFS: math.NaN()}
	s := l.open(t, filepath.Join(t.TempDir(), "l.json"), nil)
	stop := run(s)
	defer stop()
	s.Enqueue("bad.mp3")
	s.Enqueue("nan.mp3")
	s.Enqueue("ghost.mp3") // resolves but does not exist: skipped
	s.Enqueue("gone.mp3")  // does not resolve: skipped
	eventually(t, "two errors", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.errs) == 2 })
	if !s.Failed("bad.mp3", filepath.Join(l.root, "bad.mp3")) || s.Failed("ghost.mp3", filepath.Join(l.root, "ghost.mp3")) {
		t.Error("Failed")
	}
	if _, ok := s.Get("nan.mp3", filepath.Join(l.root, "nan.mp3")); ok {
		t.Error("a NaN level was kept")
	}
	l.mu.Lock()
	if !strings.Contains(l.errs[0], "bad.mp3: corrupt") || !strings.Contains(l.errs[1], "unusable") {
		t.Errorf("errors: %v", l.errs)
	}
	l.mu.Unlock()

	s.Enqueue("bad.mp3") // same version: not tried again
	l.write("x.mp3", "x")
	s.Enqueue("x.mp3")
	eventually(t, "x.mp3", func() bool { return l.count() == 3 })

	time.Sleep(5 * time.Millisecond)
	l.write("bad.mp3", "fixed now")
	delete(l.fail, "bad.mp3")
	if s.Failed("bad.mp3", filepath.Join(l.root, "bad.mp3")) {
		t.Error("a changed file still counts as failed")
	}
	s.Enqueue("bad.mp3")
	eventually(t, "the fixed file", func() bool { _, ok := s.Get("bad.mp3", filepath.Join(l.root, "bad.mp3")); return ok })
}

func TestStoppingMidMeasurementRecordsNoFailure(t *testing.T) {
	l := newLib(t, "long.mp3")
	l.block = make(chan struct{})
	s := l.open(t, filepath.Join(t.TempDir(), "l.json"), nil)
	stop := run(s)
	s.Enqueue("long.mp3")
	eventually(t, "the job to start", func() bool { return l.started() == 1 })
	stop()
	if s.Failed("long.mp3", filepath.Join(l.root, "long.mp3")) || len(l.errs) != 0 {
		t.Errorf("a cancelled measurement counted as a failure: %v", l.errs)
	}
}

func TestRescanPicksUpNewFiles(t *testing.T) {
	l := newLib(t, "a.mp3")
	files := []string{"a.mp3"}
	var mu sync.Mutex
	list := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), files...) }
	s, err := Open(filepath.Join(t.TempDir(), "l.json"), l.measure, l.resolve, Options{List: list, Rescan: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	stop := run(s)
	defer stop()
	eventually(t, "a.mp3", func() bool { return l.count() == 1 })
	l.write("b.mp3", "b")
	mu.Lock()
	files = append(files, "b.mp3")
	mu.Unlock()
	eventually(t, "b.mp3 after a rescan", func() bool { return l.count() == 2 })

	// Without a library list the rescan timer just ticks.
	s2, _ := Open(filepath.Join(t.TempDir(), "l.json"), l.measure, l.resolve, Options{Rescan: time.Millisecond})
	stop2 := run(s2)
	time.Sleep(20 * time.Millisecond)
	stop2()
}

func TestSavesWhileBusy(t *testing.T) {
	l := newLib(t, "1.mp3", "2.mp3", "3.mp3")
	l.block = make(chan struct{})
	db := filepath.Join(t.TempDir(), "l.json")
	s := l.open(t, db, func() []string { return []string{"1.mp3", "2.mp3", "3.mp3"} })
	s.every = 2
	stop := run(s)
	defer stop()
	l.block <- struct{}{}
	l.block <- struct{}{} // two measured, the third waits: the file is already saved
	eventually(t, "a save after two", func() bool { _, err := os.Stat(db); return err == nil })
	s2 := l.open(t, db, nil)
	if len(s2.db) != 2 {
		t.Errorf("saved %d", len(s2.db))
	}
	close(l.block)
}

func TestOpenAndSaveErrors(t *testing.T) {
	dir := t.TempDir()
	corrupt := filepath.Join(dir, "corrupt.json")
	os.WriteFile(corrupt, []byte("{not json"), 0o644)
	if _, err := Open(corrupt, nil, nil, Options{}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Errorf("corrupt: %v", err)
	}
	if _, err := Open(dir, nil, nil, Options{}); err == nil { // a directory cannot be read as a file
		t.Error("reading a directory")
	}
	s, err := Open(filepath.Join(dir, "new.json"), nil, nil, Options{})
	if err != nil || s.timeout != 10*time.Minute || s.rescan != 6*time.Hour {
		t.Fatalf("defaults: %v %+v", err, s)
	}
	s.onError("", nil) // the default does nothing
	s.Flush()          // nothing to save
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Error("an empty Flush wrote a file")
	}

	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o644)
	var logged []string
	s.onError = func(_ string, err error) { logged = append(logged, err.Error()) }
	s.dirty = 1
	s.path = filepath.Join(file, "under-a-file.json") // its folder cannot be made
	s.Flush()
	if len(logged) != 1 || !strings.Contains(logged[0], "saving") || s.dirty != 1 {
		t.Errorf("failed save: %v dirty=%d", logged, s.dirty)
	}
	os.Mkdir(filepath.Join(dir, "x.json.tmp"), 0o755) // the temporary file cannot be written
	s.path = filepath.Join(dir, "x.json")
	if err := s.save(); err == nil {
		t.Error("tmp write")
	}
	os.MkdirAll(filepath.Join(dir, "y.json", "full"), 0o755) // cannot be replaced by a file
	s.path = filepath.Join(dir, "y.json")
	if err := s.save(); err == nil {
		t.Error("rename over a folder")
	}
}

func TestMeasurer(t *testing.T) {
	dir := t.TempDir()
	var metered []string
	m := Measurer{
		Meter: func(_ context.Context, src string) (float64, float64, error) {
			metered = append(metered, src)
			if strings.HasSuffix(src, "bad.flac") {
				return 0, 0, errors.New("unreadable")
			}
			return -12, -0.5, nil
		},
		TempDir: filepath.Join(dir, "tmp"),
	}
	ctx := context.Background()
	if lv, err := m.Measure(ctx, "/m/song.flac", sniff.FLAC); err != nil || lv != (Level{LUFS: -12, Peak: -0.5}) || metered[0] != "/m/song.flac" {
		t.Errorf("native: %v %v %v", lv, err, metered)
	}
	if _, err := m.Measure(ctx, "/m/bad.flac", sniff.FLAC); err == nil {
		t.Error("meter failure")
	}
	if _, err := m.Measure(ctx, "/m/x.brstm", sniff.VGM); !errors.Is(err, ErrNoDecoder) {
		t.Errorf("no vgmstream: %v", err)
	}

	// Game audio is rendered to a temporary WAV, measured, and the WAV removed.
	m.Decode = func(_ context.Context, src, dst string) error {
		if strings.Contains(src, "broken") {
			return errors.New("cannot decode")
		}
		return os.WriteFile(dst, []byte("RIFF"), 0o644)
	}
	if _, err := m.Measure(ctx, "/m/x.brstm", sniff.VGM); err != nil {
		t.Fatal(err)
	}
	last := metered[len(metered)-1]
	if filepath.Dir(last) != m.TempDir || filepath.Ext(last) != ".wav" {
		t.Errorf("measured %s", last)
	}
	if left, _ := filepath.Glob(filepath.Join(m.TempDir, "*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := m.Measure(ctx, "/m/broken.brstm", sniff.VGM); err == nil || !strings.Contains(err.Error(), "cannot decode") {
		t.Errorf("decode failure: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "file"), nil, 0o644)
	m.TempDir = filepath.Join(dir, "file", "tmp")
	if _, err := m.Measure(ctx, "/m/x.brstm", sniff.VGM); err == nil {
		t.Error("temp folder under a file")
	}
}

func TestClearTemp(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "old.wav"), nil, 0o644)
	os.WriteFile(filepath.Join(dir, "keep.txt"), nil, 0o644)
	ClearTemp(dir)
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 1 || filepath.Base(left[0]) != "keep.txt" {
		t.Errorf("left: %v", left)
	}
	ClearTemp(filepath.Join(dir, "[")) // a bad pattern is ignored
}
