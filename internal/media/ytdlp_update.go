package media

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/nermline/Melotrack-Creator/internal/audit"
)

// YtDlpPackages is what pip installs for yt-dlp (the same as the Docker
// entrypoint does at start): yt-dlp with its YouTube challenge solver, and
// the PO-token provider plugin when that is used.
func YtDlpPackages(potProvider bool) []string {
	p := []string{"yt-dlp[default,curl-cffi]"}
	if potProvider {
		p = append(p, "bgutil-ytdlp-pot-provider")
	}
	return p
}

// Updater keeps yt-dlp current while the server runs. YouTube changes its
// player every few weeks and an older yt-dlp then fails to solve its
// challenges (403, missing formats). The Docker image upgrades yt-dlp only
// when the container starts, which may be weeks ago, so the updater upgrades
// it with its virtualenv's pip once a day and soon after such a failure.
type Updater struct {
	yt       *YtDlp
	pip      string
	packages []string
	pre      bool
	// OnUpdated runs after an upgrade changed the version.
	OnUpdated func(from, to string)

	mu      sync.Mutex
	running bool
	last    time.Time // last upgrade attempt
}

const (
	updateEvery   = 24 * time.Hour
	updateBackoff = 30 * time.Minute // at most one failure-driven upgrade per this
	updateTimeout = 5 * time.Minute
)

// NewUpdater returns an updater when yt-dlp lives in a Python virtualenv with
// its own pip (as in the Docker image), or nil when it was installed some
// other way (a package manager's yt-dlp is left to that package manager).
func NewUpdater(yt *YtDlp, packages []string, pre bool) *Updater {
	path, err := exec.LookPath(yt.Path)
	if err != nil {
		return nil
	}
	bin := filepath.Dir(path)
	if _, err := os.Stat(filepath.Join(bin, "..", "pyvenv.cfg")); err != nil {
		return nil
	}
	pip := filepath.Join(bin, "pip")
	if _, err := os.Stat(pip); err != nil {
		return nil
	}
	return &Updater{yt: yt, pip: pip, packages: packages, pre: pre}
}

// Run upgrades yt-dlp once a day until ctx ends.
func (u *Updater) Run(ctx context.Context) {
	t := time.NewTicker(updateEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			u.update(ctx, "daily")
		}
	}
}

// Kick upgrades yt-dlp in the background after a download failed in a way a
// newer yt-dlp may fix; repeated failures do not upgrade more than once per
// updateBackoff.
func (u *Updater) Kick(ctx context.Context, reason string) {
	u.mu.Lock()
	recent := time.Since(u.last) < updateBackoff
	u.mu.Unlock()
	if !recent {
		go u.update(ctx, reason)
	}
}

func (u *Updater) update(ctx context.Context, reason string) {
	u.mu.Lock()
	if u.running {
		u.mu.Unlock()
		return
	}
	u.running, u.last = true, time.Now()
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.running = false
		u.mu.Unlock()
	}()

	before, _ := u.yt.Version(ctx)
	// Running downloads finish first; new ones wait for the upgrade.
	u.yt.mu.Lock()
	err := u.install(ctx)
	u.yt.mu.Unlock()
	forgetVersion()
	after, _ := u.yt.Version(ctx)
	switch {
	case err != nil:
		slog.Warn("yt-dlp update failed", "reason", reason, "err", err)
		audit.Record(audit.System, "ytdlp.update_failed", "reason", reason, "version", before, "err", err.Error())
	case after == before:
		slog.Info("yt-dlp is up to date", "version", after, "reason", reason)
	default:
		slog.Info("yt-dlp updated", "from", before, "to", after, "reason", reason)
		audit.Record(audit.System, "ytdlp.updated", "from", before, "to", after, "reason", reason)
		if u.OnUpdated != nil {
			u.OnUpdated(before, after)
		}
	}
}

func (u *Updater) install(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	args := []string{"install", "--quiet", "--no-cache-dir", "--disable-pip-version-check", "--upgrade"}
	if u.pre {
		args = append(args, "--pre")
	}
	out, err := exec.CommandContext(ctx, u.pip, append(args, u.packages...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, lastLines(string(out), 3))
	}
	return nil
}
