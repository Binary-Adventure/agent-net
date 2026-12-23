package update

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

const (
	// DefaultCheckInterval is how often the daemon checks for a new release.
	DefaultCheckInterval = 6 * time.Hour
	checkTimeout         = 20 * time.Second
)

// Checker periodically checks GitHub Releases for a newer version.
type Checker struct {
	Logger         *slog.Logger
	CurrentVersion string
	Repo           string
	APIBaseURL     string
	HTTPClient     *http.Client
	Interval       time.Duration
	InitialDelay   time.Duration
	StatusPath     string
	Channel        string
}

// Run checks for updates until ctx is canceled. Errors are logged at debug
// level and never stop the loop.
func (c *Checker) Run(ctx context.Context) {
	logger := c.Logger
	if logger == nil {
		logger = slog.Default()
	}
	repo := c.Repo
	if repo == "" {
		repo = DefaultRepo
	}
	interval := c.Interval
	if interval <= 0 {
		interval = DefaultCheckInterval
	}
	if c.InitialDelay > 0 && !sleepCtx(ctx, c.InitialDelay) {
		return
	}
	for {
		if ctx.Err() != nil {
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
		res, err := Check(checkCtx, Options{
			Repo:           repo,
			CurrentVersion: c.CurrentVersion,
			Channel:        c.Channel,
			APIBaseURL:     c.APIBaseURL,
			HTTPClient:     c.HTTPClient,
		})
		cancel()
		if err != nil {
			logger.Debug("version check failed", "err", err)
		} else {
			if c.StatusPath != "" {
				st := Status{
					Checked:         true,
					Current:         res.Current,
					Latest:          res.Latest,
					UpdateAvailable: res.UpdateAvailable,
					CheckedAt:       time.Now().UTC().Format(time.RFC3339),
					Repo:            repo,
				}
				if err := writeStatus(c.StatusPath, st); err != nil {
					logger.Debug("version check status write failed", "err", err)
				}
			}
			logger.Info("version check", "current", res.Current, "latest", res.Latest, "update_available", res.UpdateAvailable, "repo", repo)
			if res.UpdateAvailable {
				logger.Warn("agentnet update available", "current", res.Current, "latest", res.Latest, "hint", "agentnet update")
			}
		}
		if !sleepCtx(ctx, interval) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
