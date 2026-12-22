// Command masterplayer is a self-hosted web music player.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"masterplayer/internal/access"
	"masterplayer/internal/api"
	"masterplayer/internal/auth"
	"masterplayer/internal/config"
	"masterplayer/internal/errlog"
	"masterplayer/internal/google"
	"masterplayer/internal/library"
	"masterplayer/internal/loudness"
	"masterplayer/internal/store"
	"masterplayer/internal/transcode"
	"masterplayer/internal/upload"
	"masterplayer/web"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe /healthz and exit (used by the Docker HEALTHCHECK)")
	flag.Parse()

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "configuration error:", err)
		os.Exit(2)
	}
	if *healthcheck {
		os.Exit(probe(cfg.Port))
	}
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func probe(port int) int {
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func run(cfg config.Config) error {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return fmt.Errorf("data directory: %w", err)
	}
	logger := errlog.New(cfg.LogPath(), 1<<20, os.Stderr)

	st, err := store.Open(cfg.StatePath())
	if err != nil {
		return err
	}
	lib, err := library.New(cfg.MusicDir, "", cfg.ReadOnly)
	if err != nil {
		return err
	}
	if lib.ReadOnly() {
		fmt.Println("library is read-only (MP_READ_ONLY or an unwritable music directory): delete and upload are disabled")
	}
	a, notice, err := setupAuth(cfg)
	if err != nil {
		return err
	}
	if !a.Disabled() { // keep sign-ins across restarts; `make logout-all` clears them
		if err := a.Persist(cfg.SessionsPath(), log.Printf); err != nil {
			return fmt.Errorf("sessions file: %w", err)
		}
	}

	var tx *transcode.Service
	if bin, err := exec.LookPath(cfg.VgmstreamBin); err == nil {
		tx, err = transcode.New(transcode.VGMStream{Bin: bin}, cfg.CacheDir(), cfg.TranscodeWorkers, cfg.CacheMB<<20)
		if err != nil {
			return fmt.Errorf("transcode cache: %w", err)
		}
	} else {
		fmt.Printf("warning: %q not found; BRSTM/BCSTM/BFSTM and other game formats will not play\n", cfg.VgmstreamBin)
	}

	// ffmpeg converts the formats browsers cannot play (WMA, APE, WavPack, WMV, FLV...) to FLAC once.
	var ff *transcode.Service
	var loud *loudness.Service
	if bin, err := exec.LookPath("ffmpeg"); err == nil {
		if loud, err = setupLoudness(cfg, lib, bin, logger); err != nil {
			return err
		}
		if probe, err := exec.LookPath("ffprobe"); err == nil {
			ff, err = transcode.New(transcode.FFmpeg{Bin: bin, Probe: probe}, filepath.Join(cfg.CacheDir(), "ffmpeg"),
				cfg.TranscodeWorkers, cfg.CacheMB<<20, transcode.WithExt(".flac"), transcode.WithTimeout(15*time.Minute))
			if err != nil {
				return fmt.Errorf("ffmpeg cache: %w", err)
			}
		}
	}
	if ff == nil {
		fmt.Println("warning: ffmpeg/ffprobe not found; WMA, APE, WavPack, WMV, FLV and similar formats will not play")
	}

	up := upload.New(lib.Root(), cfg.UploadSubdir, cfg.MaxUploadMB<<20, cfg.MinFreeMB<<20)
	nets, err := access.ParseNets(cfg.AllowedNets) // already validated by config.Load
	if err != nil {
		return err
	}
	var whois access.WhoisFunc
	if len(cfg.KnownDevices) > 0 {
		whois = access.TailscaleWhois(cfg.TailscaleSocket)
	}
	policy := access.New(nets, cfg.KnownDevices, whois, log.Printf)
	proxies, err := cfg.ProxyNets() // already validated by config.Load
	if err != nil {
		return err
	}
	visitors, err := access.ParseNets(cfg.TunnelNets)
	if err != nil {
		return err
	}
	policy.TrustProxies(proxies, visitors)
	fmt.Println(policy.Describe())
	var gc *google.Client
	if cfg.GoogleEnabled {
		gc = google.New(cfg.GoogleClientID, cfg.GoogleClientSecret, cfg.GoogleRedirectURL(), cfg.AllowedEmails)
		fmt.Printf("Google sign-in on for %d address(es); redirect URI to register: %s\n", len(cfg.AllowedEmails), cfg.GoogleRedirectURL())
	}

	srv := api.New(api.Deps{Cfg: cfg, Lib: lib, Store: st, Auth: a, TX: tx, FF: ff, Up: up, Log: logger, Static: web.FS, Access: policy, Google: gc, Loud: loud})
	httpSrv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go purgeLoop(ctx, lib, time.Duration(cfg.TrashMinutes)*time.Minute, logger)
	go up.RunJanitor(ctx, time.Duration(cfg.UploadTTLHours)*time.Hour, time.Hour)
	loudDone := make(chan struct{})
	if loud != nil {
		go func() { loud.Run(ctx); close(loudDone) }()
	} else {
		close(loudDone)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	fmt.Printf("masterplayer listening on http://localhost:%d (music: %s)\n", cfg.Port, cfg.MusicDir)
	if notice != "" {
		fmt.Println(notice)
	}

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = httpSrv.Shutdown(shutdownCtx)
	<-loudDone // it saves its results on the way out
	return err
}

// setupLoudness measures every track's loudness with ffmpeg (game audio through vgmstream
// first) so the player can even out the volume. The background work runs under nice when
// it can, so it never competes with playback or conversions.
func setupLoudness(cfg config.Config, lib *library.Library, ffmpeg string, logger *errlog.Logger) (*loudness.Service, error) {
	var low transcode.ExecFunc
	if nice, err := exec.LookPath("nice"); err == nil {
		low = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, nice, append([]string{"-n", "19", name}, args...)...).CombinedOutput()
		}
	}
	m := loudness.Measurer{
		Meter:   transcode.FFmpeg{Bin: ffmpeg, Exec: low}.Loudness,
		TempDir: filepath.Join(cfg.CacheDir(), "loudness"),
	}
	loudness.ClearTemp(m.TempDir)
	if bin, err := exec.LookPath(cfg.VgmstreamBin); err == nil {
		m.Decode = transcode.VGMStream{Bin: bin, Exec: low}.Decode
	}
	list := func() []string {
		es, err := lib.Tracks("")
		if err != nil {
			logger.Append(errlog.CodeIO, "loudness", "", err.Error())
			return nil
		}
		rels := make([]string, len(es))
		for i, e := range es {
			rels[i] = e.Path
		}
		return rels
	}
	onError := func(rel string, err error) { logger.Append(errlog.CodeDecode, "loudness", rel, err.Error()) }
	path := filepath.Join(cfg.DataDir, "loudness.json")
	opts := loudness.Options{List: list, OnError: onError}
	svc, err := loudness.Open(path, m.Measure, lib.Kind, opts)
	if err != nil && os.Rename(path, path+".bad") == nil { // only a cache: start it again
		fmt.Printf("warning: %v; moved it to %s.bad and measuring again\n", err, path)
		svc, err = loudness.Open(path, m.Measure, lib.Kind, opts)
	}
	if err != nil {
		return nil, fmt.Errorf("loudness results: %w", err)
	}
	return svc, nil
}

func purgeLoop(ctx context.Context, lib *library.Library, maxAge time.Duration, logger *errlog.Logger) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := lib.PurgeTrash(maxAge); err != nil {
				logger.Append(errlog.CodeIO, "purge", "", err.Error())
			}
		}
	}
}

const sessionTTL = 30 * 24 * time.Hour

// setupAuth turns the login on when MP_ADMIN_PASSWORD is set or Google sign-in is configured.
// With neither there is no login at all (open access) and a warning is returned.
func setupAuth(cfg config.Config) (*auth.Auth, string, error) {
	if cfg.AuthDisabled {
		return auth.New(nil, nil, true, sessionTTL),
			"WARNING: MP_ADMIN_PASSWORD is blank, so there is NO LOGIN: anyone who can reach this port can play, upload and delete. Set a password (or Google sign-in) to turn the login on.", nil
	}
	if strings.TrimSpace(cfg.AdminPassword) == "" { // Google sign-in only: no password works
		return auth.New(nil, nil, false, sessionTTL), "", nil
	}
	salt, err := auth.NewSalt()
	if err != nil {
		return nil, "", err
	}
	return auth.New(salt, auth.Hash(salt, cfg.AdminPassword), false, sessionTTL), "", nil
}
