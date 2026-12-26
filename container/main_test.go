package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testConfig(t *testing.T) config {
	t.Helper()
	root := t.TempDir()
	return config{
		GCSMountDir:    filepath.Join(root, "gcs"),
		LocalDBDir:     filepath.Join(root, "tmp", "db"),
		LocalConfigDir: filepath.Join(root, "tmp", "config"),
		FlushDir:       filepath.Join(root, "tmp", "flush"),
		ListenAddr:     "127.0.0.1:0",
		CPSAddr:        "127.0.0.1:1",
		CPSBin:         "cps",
		FlushInterval:  50 * time.Millisecond,
	}
}

func createSQLiteDB(t *testing.T, path string, statements ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
}

func queryInt(t *testing.T, path, query string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("query %q on %s: %v", query, path, err)
	}
	return n
}

func integrityCheck(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestFlushVacuumsConsistentSnapshot(t *testing.T) {
	cfg := testConfig(t)
	l := newLauncher(cfg)
	if err := l.stage(); err != nil {
		t.Fatal(err)
	}

	createSQLiteDB(t, filepath.Join(cfg.LocalDBDir, "metadata.db"),
		"CREATE TABLE books (id INTEGER PRIMARY KEY, title TEXT NOT NULL)",
		"INSERT INTO books (title) VALUES ('Dune'), ('Neuromancer')",
	)

	// Simulate Calibre-Web keeping a connection open while we snapshot.
	openConn, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(cfg.LocalDBDir, "metadata.db"))+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer openConn.Close()
	if _, err := openConn.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}

	if err := l.flushChanged(context.Background()); err != nil {
		t.Fatalf("flushChanged: %v", err)
	}

	remote := filepath.Join(cfg.GCSMountDir, "db", "metadata.db")
	if got := integrityCheck(t, remote); got != "ok" {
		t.Fatalf("remote integrity_check = %q, want ok", got)
	}
	if got := queryInt(t, remote, "SELECT COUNT(*) FROM books"); got != 2 {
		t.Fatalf("remote book count = %d, want 2", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.FlushDir, "metadata.db")); !os.IsNotExist(err) {
		t.Fatalf("snapshot temp file should be removed after flush, stat err = %v", err)
	}
}

func TestFlushSkipsUnmodifiedDatabases(t *testing.T) {
	cfg := testConfig(t)
	l := newLauncher(cfg)
	if err := l.stage(); err != nil {
		t.Fatal(err)
	}
	createSQLiteDB(t, filepath.Join(cfg.LocalDBDir, "metadata.db"),
		"CREATE TABLE books (id INTEGER PRIMARY KEY, title TEXT)",
		"INSERT INTO books (title) VALUES ('Book')",
	)
	if err := l.flushChanged(context.Background()); err != nil {
		t.Fatalf("first flush: %v", err)
	}

	remote := filepath.Join(cfg.GCSMountDir, "db", "metadata.db")
	sentinel := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(remote, sentinel, sentinel); err != nil {
		t.Fatal(err)
	}

	if err := l.flushChanged(context.Background()); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	info, err := os.Stat(remote)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(sentinel) {
		t.Fatalf("unmodified database was rewritten: remote mtime = %v", info.ModTime())
	}

	createSQLiteDB(t, filepath.Join(cfg.LocalDBDir, "metadata.db"),
		"INSERT INTO books (title) VALUES ('Second')",
	)
	if err := l.flushChanged(context.Background()); err != nil {
		t.Fatalf("third flush: %v", err)
	}
	if got := queryInt(t, remote, "SELECT COUNT(*) FROM books"); got != 2 {
		t.Fatalf("remote book count after change = %d, want 2", got)
	}
}

func TestStageCopiesRemoteDatabases(t *testing.T) {
	cfg := testConfig(t)
	createSQLiteDB(t, filepath.Join(cfg.GCSMountDir, "db", "metadata.db"),
		"CREATE TABLE books (id INTEGER PRIMARY KEY)",
		"INSERT INTO books (id) VALUES (1)",
	)
	createSQLiteDB(t, filepath.Join(cfg.GCSMountDir, "db", "app.db"),
		"CREATE TABLE settings (id INTEGER PRIMARY KEY)",
		"INSERT INTO settings (id) VALUES (7)",
	)

	l := newLauncher(cfg)
	if err := l.stage(); err != nil {
		t.Fatal(err)
	}
	if got := queryInt(t, filepath.Join(cfg.LocalDBDir, "metadata.db"), "SELECT COUNT(*) FROM books"); got != 1 {
		t.Fatalf("staged metadata books = %d, want 1", got)
	}
	if got := queryInt(t, filepath.Join(cfg.LocalConfigDir, "app.db"), "SELECT id FROM settings"); got != 7 {
		t.Fatalf("staged app settings = %d, want 7", got)
	}
	// Freshly staged DBs match their remote versions, so they are not dirty.
	if err := l.flushChanged(context.Background()); err != nil {
		t.Fatalf("flushChanged: %v", err)
	}
}

func TestProxyInjectsSchemeHeaders(t *testing.T) {
	type captured struct {
		scheme     string
		proto      string
		host       string
		reqHost    string
		requestURI string
	}
	gotCh := make(chan captured, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCh <- captured{
			scheme:     r.Header.Get("X-Scheme"),
			proto:      r.Header.Get("X-Forwarded-Proto"),
			host:       r.Header.Get("X-Forwarded-Host"),
			reqHost:    r.Host,
			requestURI: r.RequestURI,
		}
		io.WriteString(w, "proxied")
	}))
	defer upstream.Close()

	handler := newHandler(strings.TrimPrefix(upstream.URL, "http://"))
	req := httptest.NewRequest(http.MethodGet, "http://calibre.example.run.app/opds?page=2", nil)
	req.Host = "calibre.example.run.app"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "proxied" {
		t.Fatalf("proxy response = %d %q", rec.Code, rec.Body.String())
	}
	got := <-gotCh
	if got.scheme != "https" {
		t.Fatalf("X-Scheme = %q, want https", got.scheme)
	}
	if got.proto != "https" {
		t.Fatalf("X-Forwarded-Proto = %q, want https", got.proto)
	}
	if got.host != "calibre.example.run.app" {
		t.Fatalf("X-Forwarded-Host = %q, want calibre.example.run.app", got.host)
	}
	if got.reqHost != "calibre.example.run.app" {
		t.Fatalf("Host header = %q, want calibre.example.run.app", got.reqHost)
	}
	if got.requestURI != "/opds?page=2" {
		t.Fatalf("RequestURI = %q, want /opds?page=2", got.requestURI)
	}
}

func TestRobotsNoIndexAndBotBlocking(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "proxied")
	}))
	defer upstream.Close()
	handler := newHandler(strings.TrimPrefix(upstream.URL, "http://"))

	// robots.txt denies all crawling.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "User-agent: *\nDisallow: /\n" {
		t.Fatalf("robots.txt = %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Robots-Tag") != noIndexHeader {
		t.Fatalf("robots X-Robots-Tag = %q", rec.Header().Get("X-Robots-Tag"))
	}

	// Search/AI crawlers are rejected before reaching Calibre-Web.
	for _, ua := range []string{
		"GPTBot/1.0",
		"ClaudeBot/1.0",
		"Googlebot/2.1 (+http://www.google.com/bot.html)",
		"bingbot/2.0",
		"CCBot/2.0",
		"PerplexityBot/1.0",
		"Some random crawler",
	} {
		req := httptest.NewRequest(http.MethodGet, "/opds", nil)
		req.Header.Set("User-Agent", ua)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("crawler %q got %d, want 403", ua, rec.Code)
		}
	}

	// Normal browser and KOReader/Kobo clients still reach the upstream, with
	// X-Robots-Tag applied even though upstream doesn't send it.
	for _, ua := range []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
		"KOReader/2026.07.1",
		"Kobo/4.38",
	} {
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		req.Header.Set("User-Agent", ua)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "proxied" {
			t.Fatalf("normal client %q got %d %q", ua, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Robots-Tag") != noIndexHeader {
			t.Fatalf("normal client %q missing X-Robots-Tag: %q", ua, rec.Header().Get("X-Robots-Tag"))
		}
	}
}

func TestHealthz(t *testing.T) {
	// Closed port -> 503 while Calibre-Web is booting.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closed.Addr().String()
	closed.Close()

	rec := httptest.NewRecorder()
	newHandler(closedAddr).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("healthz while down = %d, want 503", rec.Code)
	}

	// Listening port -> 200.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	rec = httptest.NewRecorder()
	newHandler(ln.Addr().String()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz while up = %d, want 200", rec.Code)
	}
}

func TestSIGTERMFinalFlush(t *testing.T) {
	root := t.TempDir()
	fixture := filepath.Join(root, "fixture.db")
	createSQLiteDB(t, fixture,
		"CREATE TABLE settings (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO settings (name) VALUES ('saved-on-sigterm')",
	)

	cfg := testConfig(t)
	script := filepath.Join(root, "fake-cps.sh")
	scriptBody := fmt.Sprintf(`#!/bin/sh
db=""
while [ $# -gt 0 ]; do
  case "$1" in
    -p) shift; db="$1" ;;
  esac
  shift
done
cp '%s' "$db"
exec sleep 300
`, fixture)
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.CPSBin = script

	done := make(chan int, 1)
	go func() {
		done <- run(cfg)
	}()

	appDB := filepath.Join(cfg.LocalConfigDir, "app.db")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(appDB); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake cps never created app.db")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("launcher exit code = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("launcher did not shut down after SIGTERM")
	}

	remote := filepath.Join(cfg.GCSMountDir, "db", "app.db")
	if got := integrityCheck(t, remote); got != "ok" {
		t.Fatalf("remote app.db integrity = %q, want ok", got)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(remote)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	if err := db.QueryRow("SELECT name FROM settings").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "saved-on-sigterm" {
		t.Fatalf("remote app.db setting = %q, want saved-on-sigterm", name)
	}
}

func TestMergeEnvOverrides(t *testing.T) {
	merged := mergeEnv([]string{"A=1", "B=2"}, map[string]string{"B": "override", "C": "3"})
	got := map[string]string{}
	for _, entry := range merged {
		k, v, _ := strings.Cut(entry, "=")
		if _, dup := got[k]; dup {
			t.Fatalf("duplicate env key %q in %v", k, merged)
		}
		got[k] = v
	}
	if got["A"] != "1" || got["B"] != "override" || got["C"] != "3" {
		t.Fatalf("merged env = %v", got)
	}
}
