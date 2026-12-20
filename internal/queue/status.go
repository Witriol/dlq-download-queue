package queue

import (
	"net/url"
	"strings"
)

// IsWebshareJob detects webshare either from explicit site or URL host/path fallback.
func IsWebshareJob(site, rawURL string) bool {
	if strings.EqualFold(strings.TrimSpace(site), "webshare") {
		return true
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	if u, err := url.Parse(rawURL); err == nil {
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if strings.Contains(host, "webshare.cz") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(rawURL), "webshare.cz")
}

// IsMegaJob detects MEGA either from explicit site or URL host fallback.
func IsMegaJob(site, rawURL string) bool {
	if strings.EqualFold(strings.TrimSpace(site), "mega") {
		return true
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	if u, err := url.Parse(rawURL); err == nil {
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if strings.Contains(host, "mega.nz") || strings.Contains(host, "mega.co.nz") {
			return true
		}
	}
	lower := strings.ToLower(rawURL)
	return strings.Contains(lower, "mega.nz") || strings.Contains(lower, "mega.co.nz")
}

// IsFastshareJob detects Fastshare either from explicit site or URL host.
func IsFastshareJob(site, rawURL string) bool {
	if strings.EqualFold(strings.TrimSpace(site), "fastshare") {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, domain := range []string{"fastshare.cloud", "fastshare.cz"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// IsRestartOnlyJob reports hosts that ignore Range: pause means stop and
// resume means requeue.
func IsRestartOnlyJob(site, rawURL string) bool {
	return IsWebshareJob(site, rawURL) || IsFastshareJob(site, rawURL)
}

// DisplayStatus maps internal paused state to user-facing stopped label for restart-only jobs.
func DisplayStatus(status, site, rawURL string) string {
	if status == StatusPaused && IsRestartOnlyJob(site, rawURL) {
		return "stopped"
	}
	return status
}
