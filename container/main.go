// calibre-launcher supervises Calibre-Web inside a scale-to-zero Cloud Run
// container backed by a GCS FUSE mount.
//
// Responsibilities:
//   - Stage metadata.db / app.db from GCS onto fast local storage.
//   - Run Calibre-Web (cps) bound to localhost.
//   - Reverse-proxy public traffic to it, adding the headers Calibre-Web needs
//     to build correct external URLs behind Cloud Run's TLS terminator.
//   - Periodically persist consistent SQLite snapshots back to GCS using
//     VACUUM INTO + PRAGMA integrity_check.
//   - Flush once more on SIGTERM/SIGINT before exiting.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultListenPort = "8080"
	defaultCPort      = "8083"

	flushTimeout      = 20 * time.Second
	finalFlushTimeout = 4 * time.Second
	drainTimeout      = 2 * time.Second
	cpsStopTimeout    = 4 * time.Second
)

type config struct {
	GCSMountDir    string
	LocalDBDir     string
	LocalConfigDir string
	FlushDir       string
	ListenAddr     string
	CPSAddr        string
	CPSBin         string
	FlushInterval  time.Duration
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func loadConfig() config {
	port := envOr("PORT", defaultListenPort)
	cpsPort := envOr("CPS_PORT", defaultCPort)
	flushInterval := 30 * time.Second
	if raw := os.Getenv("FLUSH_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			flushInterval = d
		} else {
			log.Printf("invalid FLUSH_INTERVAL %q, using %s", raw, flushInterval)
		}
	}
	return config{
		GCSMountDir:    envOr("GCS_MOUNT_DIR", "/mnt/gcs"),
		LocalDBDir:     envOr("LOCAL_DB_DIR", "/tmp/db"),
		LocalConfigDir: envOr("LOCAL_CONFIG_DIR", "/tmp/config"),
		FlushDir:       envOr("FLUSH_DIR", "/tmp/flush"),
		ListenAddr:     ":" + port,
		CPSAddr:        net.JoinHostPort("127.0.0.1", cpsPort),
		CPSBin:         envOr("CPS_BIN", "cps"),
		FlushInterval:  flushInterval,
	}
}

type fileState struct {
	exists bool
	size   int64
	mtime  time.Time
}

func (s fileState) equal(other fileState) bool {
	return s.exists == other.exists && s.size == other.size && s.mtime.Equal(other.mtime)
}

func fileStateOf(path string) (fileState, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileState{}, nil
	}
	if err != nil {
		return fileState{}, err
	}
	return fileState{exists: true, size: info.Size(), mtime: info.ModTime()}, nil
}

type dbFile struct {
	name     string
	local    string
	remote   string
	snapshot string
}

type launcher struct {
	cfg     config
	dbs     []dbFile
	mu      sync.Mutex
	flushed map[string]fileState
}

func newLauncher(cfg config) *launcher {
	if cfg.FlushDir == "" {
		cfg.FlushDir = filepath.Join(os.TempDir(), "flush")
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 30 * time.Second
	}
	remoteDir := filepath.Join(cfg.GCSMountDir, "db")
	l := &launcher{
		cfg:     cfg,
		flushed: make(map[string]fileState),
	}
	l.dbs = []dbFile{
		{
			name:     "metadata.db",
			local:    filepath.Join(cfg.LocalDBDir, "metadata.db"),
			remote:   filepath.Join(remoteDir, "metadata.db"),
			snapshot: filepath.Join(cfg.FlushDir, "metadata.db"),
		},
		{
			name:     "app.db",
			local:    filepath.Join(cfg.LocalConfigDir, "app.db"),
			remote:   filepath.Join(remoteDir, "app.db"),
			snapshot: filepath.Join(cfg.FlushDir, "app.db"),
		},
	}
	return l
}

// stage creates the local working directories and copies the latest remote
// databases (if any) into local tmpfs before Calibre-Web starts.
func (l *launcher) stage() error {
	dirs := []string{
		l.cfg.LocalDBDir,
		l.cfg.LocalConfigDir,
		filepath.Join(l.cfg.LocalConfigDir, "cache"),
		l.cfg.FlushDir,
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	// Ensure the split-library prefix exists even for a brand-new, empty
	// bucket. With implicit-dirs=true GCS FUSE only shows directories that
	// have objects under them, and Calibre-Web validates the split dir path.
	booksDir := filepath.Join(l.cfg.GCSMountDir, "books")
	if err := os.MkdirAll(booksDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", booksDir, err)
	}
	for i := range l.dbs {
		db := &l.dbs[i]
		if err := copyIfExists(db.remote, db.local); err != nil {
			return fmt.Errorf("stage %s: %w", db.name, err)
		}
		st, err := fileStateOf(db.local)
		if err != nil {
			return fmt.Errorf("stat staged %s: %w", db.name, err)
		}
		l.flushed[db.name] = st
	}
	return nil
}

func copyIfExists(src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// flushChanged persists every local database whose (mtime, size) differs from
// the last successfully flushed version. A failed database is retried on the
// next call because its recorded state is only updated after success.
func (l *launcher) flushChanged(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	var errs []error
	for i := range l.dbs {
		db := &l.dbs[i]
		st, err := fileStateOf(db.local)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", db.name, err))
			continue
		}
		if !st.exists {
			continue
		}
		if prev, ok := l.flushed[db.name]; ok && prev.equal(st) {
			continue
		}
		if err := l.flushOne(ctx, db); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", db.name, err))
			continue
		}
		l.flushed[db.name] = st
		log.Printf("flushed %s (%d bytes) -> %s", db.name, st.size, db.remote)
	}
	return errors.Join(errs...)
}

func openSQLite(dsn string) (*sql.DB, error) {
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	return conn, nil
}

// flushOne creates a transactionally consistent snapshot with VACUUM INTO,
// verifies it, and writes it to GCS FUSE (where object writes are atomic and
// versioned by the bucket's object versioning policy).
func (l *launcher) flushOne(ctx context.Context, db *dbFile) error {
	if err := os.MkdirAll(filepath.Dir(db.snapshot), 0o755); err != nil {
		return err
	}
	if err := os.Remove(db.snapshot); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer os.Remove(db.snapshot)

	localDSN := "file:" + filepath.ToSlash(db.local) + "?_pragma=busy_timeout(5000)"
	conn, err := openSQLite(localDSN)
	if err != nil {
		return err
	}
	_, execErr := conn.ExecContext(ctx, "VACUUM INTO ?", db.snapshot)
	closeErr := conn.Close()
	if execErr != nil {
		return fmt.Errorf("vacuum into: %w", execErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close local db: %w", closeErr)
	}

	snapDSN := "file:" + filepath.ToSlash(db.snapshot) + "?mode=ro"
	snap, err := openSQLite(snapDSN)
	if err != nil {
		return err
	}
	var result string
	checkErr := snap.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result)
	closeErr = snap.Close()
	if checkErr != nil {
		return fmt.Errorf("integrity_check: %w", checkErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close snapshot: %w", closeErr)
	}
	if result != "ok" {
		return fmt.Errorf("integrity_check failed: %s", result)
	}

	if err := copyFile(db.snapshot, db.remote); err != nil {
		return fmt.Errorf("write %s: %w", db.remote, err)
	}
	return nil
}

// runFlusher periodically persists modified databases until ctx is canceled.
func (l *launcher) runFlusher(ctx context.Context) {
	ticker := time.NewTicker(l.cfg.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			flushCtx, cancel := context.WithTimeout(ctx, flushTimeout)
			if err := l.flushChanged(flushCtx); err != nil {
				log.Printf("periodic db flush failed: %v", err)
			}
			cancel()
		}
	}
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if _, overridden := overrides[key]; overridden {
			continue
		}
		out = append(out, entry)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}

func (l *launcher) startCPS() (*exec.Cmd, <-chan error, error) {
	host, port, err := net.SplitHostPort(l.cfg.CPSAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid CPS_ADDR %q: %w", l.cfg.CPSAddr, err)
	}
	appDB := filepath.Join(l.cfg.LocalConfigDir, "app.db")
	// Note: the `cps` CLI has no port flag. It reads the port from app.db
	// (default 8083) or CALIBRE_PORT when the database is first created, and
	// -i sets the bind address. "-o" is the log file path, not a port.
	cmd := exec.Command(l.cfg.CPSBin, "-i", host, "-p", appDB)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = mergeEnv(os.Environ(), map[string]string{
		"CALIBRE_PORT":     port,
		"CALIBRE_DBPATH":   l.cfg.LocalConfigDir,
		"CACHE_DIRECTORY":  filepath.Join(l.cfg.LocalConfigDir, "cache"),
		"PYTHONUNBUFFERED": "1",
	})
	// Put cps in its own process group so shutdown also reaches any helpers
	// it spawned after we send SIGTERM.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	return cmd, waitCh, nil
}

func stopCPS(cmd *exec.Cmd, waitCh <-chan error, timeout time.Duration) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-waitCh:
		return nil
	case <-time.After(timeout):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-waitCh:
			return nil
		case <-time.After(time.Second):
			return fmt.Errorf("timed out waiting for cps (pid %d) to exit", pid)
		}
	}
}

// newProxy builds the reverse proxy that forwards requests to Calibre-Web.
// Cloud Run terminates TLS, so X-Forwarded-Proto=https must be translated to
// X-Scheme (read by Calibre-Web's reverseproxy middleware) for OPDS and Kobo
// links to be generated with https:// URLs.
func newProxy(cpsAddr string) *httputil.ReverseProxy {
	target, _ := url.Parse("http://" + cpsAddr)
	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		externalHost := req.Host
		proto := req.Header.Get("X-Forwarded-Proto")
		if proto == "" && req.TLS != nil {
			proto = "https"
		}
		originalDirector(req)
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
			req.Header.Set("X-Scheme", proto)
		}
		if externalHost != "" {
			req.Header.Set("X-Forwarded-Host", externalHost)
		}
	}
	return proxy
}

func healthzHandler(cpsAddr string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, err := net.DialTimeout("tcp", cpsAddr, 500*time.Millisecond)
		if err != nil {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		conn.Close()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	}
}

const robotsTxt = "User-agent: *\nDisallow: /\n"

const noIndexHeader = "noindex, nofollow, noarchive, nosnippet, noimageindex"

// crawlerUserAgentTokens blocks common search/AI crawlers and generic bot
// agents. Normal browsers, KOReader, and Kobo clients do not contain these
// tokens. User-Agent checks are best-effort; robots.txt and X-Robots-Tag are
// the standards-based signals for well-behaved indexers.
var crawlerUserAgentTokens = []string{
	// AI crawlers / training and assistant agents
	"gptbot", "oai-searchbot", "chatgpt-user",
	"claudebot", "claude-web", "anthropic-ai",
	"google-extended", "ccbot", "perplexitybot", "perplexity-user",
	"bytespider", "amazonbot", "applebot", "applebot-extended",
	"meta-externalagent", "facebookexternalhit", "facebookbot",
	"duckassistbot", "cohere-ai", "diffbot", "omgilibot", "imagesiftbot",
	"youbot", "ai2bot", "petalbot", "timpibot", "webzio-extended",
	// Generic crawler markers (also catch Googlebot, Bingbot, etc.)
	"bot", "crawler", "spider", "scrapy", "httrack", "headlesschrome",
}

func isCrawler(userAgent string) bool {
	ua := strings.ToLower(userAgent)
	for _, token := range crawlerUserAgentTokens {
		if strings.Contains(ua, token) {
			return true
		}
	}
	return false
}

func newHandler(cpsAddr string) http.Handler {
	proxy := newProxy(cpsAddr)
	healthz := healthzHandler(cpsAddr)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", noIndexHeader)

		if isCrawler(r.UserAgent()) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		if r.URL.Path == "/robots.txt" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, robotsTxt)
			return
		}

		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			healthz(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

func run(cfg config) int {
	log.SetFlags(log.LstdFlags | log.LUTC)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	l := newLauncher(cfg)
	if err := l.stage(); err != nil {
		log.Printf("cold start staging failed: %v", err)
		return 1
	}

	cmd, waitCh, err := l.startCPS()
	if err != nil {
		log.Printf("failed to start cps: %v", err)
		return 1
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           newHandler(cfg.CPSAddr),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErrCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrCh <- err
			return
		}
		serverErrCh <- nil
	}()

	flushCtx, stopFlusher := context.WithCancel(context.Background())
	var flushWG sync.WaitGroup
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		l.runFlusher(flushCtx)
	}()

	exitCode := 0
	cpsExited := false
	select {
	case <-ctx.Done():
		log.Printf("shutdown signal received")
	case err := <-waitCh:
		cpsExited = true
		exitCode = 1
		if err != nil {
			log.Printf("cps exited unexpectedly: %v", err)
		} else {
			log.Printf("cps exited unexpectedly")
		}
	case err := <-serverErrCh:
		exitCode = 1
		if err != nil {
			log.Printf("http server failed: %v", err)
		} else {
			log.Printf("http server stopped unexpectedly")
		}
	}

	stopFlusher()
	flushWG.Wait()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), drainTimeout)
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http server shutdown: %v", err)
	}
	cancelShutdown()

	if !cpsExited {
		if err := stopCPS(cmd, waitCh, cpsStopTimeout); err != nil {
			log.Printf("stopping cps: %v", err)
		}
	}

	finalCtx, cancelFinal := context.WithTimeout(context.Background(), finalFlushTimeout)
	if err := l.flushChanged(finalCtx); err != nil {
		log.Printf("final db flush failed: %v", err)
		if exitCode == 0 {
			exitCode = 1
		}
	}
	cancelFinal()

	if exitCode == 0 {
		log.Printf("shutdown complete")
	}
	return exitCode
}

func main() {
	os.Exit(run(loadConfig()))
}
