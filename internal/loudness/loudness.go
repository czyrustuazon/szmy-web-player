// Package loudness measures how loud each track sounds (EBU R128 integrated loudness and
// true peak) once, keeps the results in a JSON file, and hands them to the player, which
// turns loud tracks down and quiet ones up so the whole library plays at one level.
// The audio files are never changed.
//
// One worker measures at a time. Tracks the player asks about (now playing, up next) go
// ahead of the background sweep, which walks the library and measures whatever is new.
package loudness

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"masterplayer/internal/sniff"
)

// Level is what the player needs to even out a track.
type Level struct {
	LUFS float64 `json:"lufs"` // integrated loudness (EBU R128)
	Peak float64 `json:"peak"` // true peak, dBTP
}

// entry is a Level remembered for one version of a file: a changed size or modification
// time means the file was replaced and is measured again.
type entry struct {
	Level
	Size int64 `json:"size"`
	Mod  int64 `json:"mod"` // modification time, Unix nanoseconds
}

// MeasureFunc measures one file.
type MeasureFunc func(ctx context.Context, abs string, kind sniff.Kind) (Level, error)

// ResolveFunc turns a library path into its format and absolute path (library.Kind).
type ResolveFunc func(rel string) (sniff.Kind, string, error)

// Service is safe for concurrent use. Run does the measuring.
type Service struct {
	path    string
	measure MeasureFunc
	resolve ResolveFunc
	list    func() []string // every track in the library, for the sweep; nil means no sweep
	onError func(rel string, err error)
	timeout time.Duration // per measurement
	rescan  time.Duration // how often the sweep looks for new files
	every   int           // measurements between saves while busy

	jobs chan string

	mu     sync.Mutex
	db     map[string]entry
	failed map[string]entry // files that could not be measured (Level unused), so they are not retried until they change
	queued map[string]bool
	dirty  int
}

// Options configure a Service. Zero values take the defaults.
type Options struct {
	List    func() []string
	OnError func(rel string, err error)
	Timeout time.Duration // default 10 minutes
	Rescan  time.Duration // default 6 hours
}

// Open loads the results kept at path (a missing file starts empty).
func Open(path string, measure MeasureFunc, resolve ResolveFunc, o Options) (*Service, error) {
	s := &Service{
		path: path, measure: measure, resolve: resolve, list: o.List, onError: o.OnError,
		timeout: o.Timeout, rescan: o.Rescan, every: 20,
		jobs: make(chan string, 64), db: map[string]entry{}, failed: map[string]entry{}, queued: map[string]bool{},
	}
	if s.timeout <= 0 {
		s.timeout = 10 * time.Minute
	}
	if s.rescan <= 0 {
		s.rescan = 6 * time.Hour
	}
	if s.onError == nil {
		s.onError = func(string, error) {}
	}
	data, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &s.db); err != nil {
			return nil, fmt.Errorf("%s is corrupt: %w", path, err)
		}
	}
	return s, nil
}

func stamp(abs string) (entry, bool) {
	st, err := os.Stat(abs)
	if err != nil {
		return entry{}, false
	}
	return entry{Size: st.Size(), Mod: st.ModTime().UnixNano()}, true
}

func finite(vs ...float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func same(a, b entry) bool { return a.Size == b.Size && a.Mod == b.Mod }

// Get returns the measured level of the file at rel (whose absolute path is abs), if it
// was measured since it last changed.
func (s *Service) Get(rel, abs string) (Level, bool) {
	now, ok := stamp(abs)
	if !ok {
		return Level{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.db[rel]
	if !ok || !same(e, now) {
		return Level{}, false
	}
	return e.Level, true
}

// Failed reports whether the current version of the file could not be measured.
func (s *Service) Failed(rel, abs string) bool {
	now, ok := stamp(abs)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.failed[rel]
	return ok && same(e, now)
}

// Enqueue asks for rel to be measured ahead of the sweep. It never blocks: when the queue
// is full the request is dropped, and the sweep or a later request catches the file.
func (s *Service) Enqueue(rel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queued[rel] {
		return
	}
	select {
	case s.jobs <- rel:
		s.queued[rel] = true
	default:
	}
}

// Run measures until ctx ends: queued requests first, then the sweep, which repeats every
// Rescan to pick up new files. It saves the results when idle, every few measurements
// while busy, and before it returns.
func (s *Service) Run(ctx context.Context) {
	defer s.Flush()
	var sweep []string
	if s.list != nil {
		sweep = s.startSweep()
	}
	timer := time.NewTimer(s.rescan)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case rel := <-s.jobs:
			s.take(ctx, rel)
			continue
		default:
		}
		if len(sweep) > 0 {
			rel := sweep[0]
			sweep = sweep[1:]
			s.do(ctx, rel)
			continue
		}
		s.Flush()
		select {
		case <-ctx.Done():
		case rel := <-s.jobs:
			s.take(ctx, rel)
		case <-timer.C:
			if s.list != nil {
				sweep = s.startSweep()
			}
			timer.Reset(s.rescan)
		}
	}
}

func (s *Service) take(ctx context.Context, rel string) {
	s.mu.Lock()
	delete(s.queued, rel)
	s.mu.Unlock()
	s.do(ctx, rel)
}

// startSweep lists the library and forgets results for files that are gone.
func (s *Service) startSweep() []string {
	rels := s.list()
	s.mu.Lock()
	keys := make([]string, 0, len(s.db))
	for k := range s.db {
		keys = append(keys, k)
	}
	s.mu.Unlock()
	for _, k := range keys {
		if _, _, err := s.resolve(k); err != nil {
			s.mu.Lock()
			delete(s.db, k)
			s.dirty++
			s.mu.Unlock()
		}
	}
	return rels
}

// do measures rel unless its current version is already known (or known to fail).
func (s *Service) do(ctx context.Context, rel string) {
	kind, abs, err := s.resolve(rel)
	if err != nil {
		return // gone, or not audio
	}
	now, ok := stamp(abs)
	if !ok {
		return
	}
	if _, ok := s.Get(rel, abs); ok || s.Failed(rel, abs) {
		return
	}
	mctx, cancel := context.WithTimeout(ctx, s.timeout)
	lv, err := s.measure(mctx, abs, kind)
	cancel()
	if err == nil && !finite(lv.LUFS, lv.Peak) {
		err = fmt.Errorf("unusable measurement %+v", lv)
	}
	if err != nil {
		if ctx.Err() != nil {
			return // shutting down: try again next start
		}
		s.mu.Lock()
		s.failed[rel] = now
		s.mu.Unlock()
		s.onError(rel, err)
		return
	}
	now.Level = lv
	s.mu.Lock()
	s.db[rel] = now
	s.dirty++
	save := s.dirty >= s.every
	s.mu.Unlock()
	if save {
		s.Flush()
	}
}

// Flush writes the results if anything changed since the last save.
func (s *Service) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty == 0 {
		return
	}
	if err := s.save(); err != nil {
		s.onError("", fmt.Errorf("saving %s: %w", s.path, err))
		return
	}
	s.dirty = 0
}

func (s *Service) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, _ := json.Marshal(s.db) // cannot fail: do stores finite numbers only
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// ErrNoDecoder means a game-audio file came up and vgmstream is not installed.
var ErrNoDecoder = errors.New("vgmstream-cli is not installed")

// Measurer measures with ffmpeg. Game audio (which ffmpeg cannot read) is first rendered
// to a temporary WAV by vgmstream, so measuring never fills the playback cache.
type Measurer struct {
	Meter   func(ctx context.Context, src string) (lufs, peak float64, err error) // transcode.FFmpeg.Loudness
	Decode  func(ctx context.Context, src, dst string) error                      // vgmstream; nil when missing
	TempDir string
}

// Measure is a MeasureFunc.
func (m Measurer) Measure(ctx context.Context, abs string, kind sniff.Kind) (Level, error) {
	src := abs
	if kind == sniff.VGM {
		if m.Decode == nil {
			return Level{}, ErrNoDecoder
		}
		if err := os.MkdirAll(m.TempDir, 0o755); err != nil {
			return Level{}, err
		}
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		src = filepath.Join(m.TempDir, hex.EncodeToString(b)+".wav")
		defer os.Remove(src)
		if err := m.Decode(ctx, abs, src); err != nil {
			return Level{}, err
		}
	}
	lufs, peak, err := m.Meter(ctx, src)
	if err != nil {
		return Level{}, err
	}
	return Level{LUFS: lufs, Peak: peak}, nil
}

// ClearTemp removes WAVs a previous run left behind (it was stopped mid-measurement).
func ClearTemp(dir string) {
	if parts, err := filepath.Glob(filepath.Join(dir, "*.wav")); err == nil {
		for _, p := range parts {
			os.Remove(p)
		}
	}
}
