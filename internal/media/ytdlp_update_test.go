package media

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nermline/Melotrack-Creator/internal/store"
)

// fakeVenv makes a virtualenv whose yt-dlp prints the version in a file and
// whose pip "upgrades" it to newVersion, recording its arguments.
func fakeVenv(t *testing.T, oldVersion, newVersion string) (ytPath, pipLog string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(dir, "pyvenv.cfg"), []byte("home = /usr/bin\n"), 0o644)
	version := filepath.Join(dir, "version")
	os.WriteFile(version, []byte(oldVersion), 0o644)
	pipLog = filepath.Join(dir, "pip.log")
	ytPath = filepath.Join(bin, "yt-dlp")
	os.WriteFile(ytPath, []byte("#!/bin/sh\ncat "+version+"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "pip"), []byte("#!/bin/sh\necho \"$@\" >> "+pipLog+"\nprintf %s "+newVersion+" > "+version+"\n"), 0o755)
	return ytPath, pipLog
}

func TestUpdaterUpgradesYtDlp(t *testing.T) {
	ytPath, pipLog := fakeVenv(t, "2026.10.26", "2026.12.12")
	forgetVersion()
	t.Cleanup(forgetVersion)
	yt := &YtDlp{Path: ytPath}
	u := NewUpdater(yt, YtDlpPackages(true), true)
	if u == nil {
		t.Fatal("a yt-dlp in a virtualenv must get an updater")
	}
	got := make(chan [2]string, 1)
	u.OnUpdated = func(from, to string) { got <- [2]string{from, to} }

	u.Kick(context.Background(), "test")
	select {
	case v := <-got:
		if v != [2]string{"2026.10.26", "2026.12.12"} {
			t.Fatalf("updated %v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no upgrade")
	}
	args, _ := os.ReadFile(pipLog)
	if a := string(args); !strings.Contains(a, "install") || !strings.Contains(a, "--upgrade") || !strings.Contains(a, "--pre") ||
		!strings.Contains(a, "yt-dlp[default,curl-cffi]") || !strings.Contains(a, "bgutil-ytdlp-pot-provider") {
		t.Fatalf("pip %s", a)
	}
	if v, _ := yt.Version(context.Background()); v != "2026.12.12" {
		t.Fatalf("version after upgrade = %q", v)
	}

	// Another failure right away does not upgrade again.
	u.Kick(context.Background(), "test")
	time.Sleep(200 * time.Millisecond)
	if args2, _ := os.ReadFile(pipLog); strings.Count(string(args2), "install") != 1 {
		t.Fatalf("upgraded again within the backoff: %s", args2)
	}
}

// A yt-dlp from a package manager (no virtualenv) is left alone.
func TestNoUpdaterOutsideVirtualenv(t *testing.T) {
	dir := t.TempDir()
	yt := filepath.Join(dir, "yt-dlp")
	os.WriteFile(yt, []byte("#!/bin/sh\necho 2026.01.01\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "pip"), []byte("#!/bin/sh\n"), 0o755)
	if NewUpdater(&YtDlp{Path: yt}, YtDlpPackages(false), false) != nil {
		t.Fatal("updater for a yt-dlp outside a virtualenv")
	}
}

// After yt-dlp was upgraded, songs that failed because it was outdated are
// downloaded again; other failures are left for the organiser.
func TestRetryOutdatedDownloads(t *testing.T) {
	m, _ := newTestManager(t)
	outdated := store.Media{YouTubeID: "aaaaaaaaaaa", Status: store.MediaError, ErrorCode: CodeOutdated, SourceKind: "youtube"}
	forbidden := store.Media{YouTubeID: "bbbbbbbbbbb", Status: store.MediaError, ErrorCode: "forbidden", SourceKind: "youtube"}
	private := store.Media{YouTubeID: "ccccccccccc", Status: store.MediaError, ErrorCode: "unavailable", SourceKind: "youtube"}
	for _, med := range []*store.Media{&outdated, &forbidden, &private} {
		m.db.Create(med)
	}
	m.retryOutdated()
	for med, want := range map[*store.Media]string{&outdated: store.MediaPending, &forbidden: store.MediaPending, &private: store.MediaError} {
		var got store.Media
		m.db.First(&got, med.ID)
		if got.Status != want {
			t.Errorf("%s (%s): status %s, want %s", med.YouTubeID, med.ErrorCode, got.Status, want)
		}
	}
}
