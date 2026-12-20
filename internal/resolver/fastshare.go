package resolver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	fastshareBase         = "https://fastshare.cloud"
	fastshareTimeout      = 30 * time.Second
	fastshareBodyLimit    = 64 << 10
	fastshareRedirectBody = 512 // observed busy answer is 76 bytes
	fastshareUserAgent    = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	fastshareLinkMarker   = "download_free.php"
	fastsharePeakMarker   = "fs-trial"
	fastshareBusyMarker   = "free-stahovani"
	fastshareFreePath     = "/free/"
	fastshareFreeLang     = "cs"
	fastshareErrIDAbsent  = "fastshare_id_not_found"
)

type fastshareResolver struct {
	baseURL string
	client  *http.Client
}

func NewFastshareResolver() Resolver {
	return newFastshareResolver(fastshareBase, nil)
}

func newFastshareResolver(baseURL string, client *http.Client) *fastshareResolver {
	if client == nil {
		client = &http.Client{Timeout: fastshareTimeout}
	}
	// Redirects carry the result; never follow them. Copy so a caller's client is untouched.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &fastshareResolver{baseURL: strings.TrimRight(baseURL, "/"), client: &c}
}

func (r *fastshareResolver) CanHandle(rawURL string) bool {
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

func (r *fastshareResolver) Resolve(ctx context.Context, rawURL string) (*ResolvedTarget, error) {
	rawURL = strings.TrimSpace(rawURL)
	id, slug, err := parseFastshareURL(rawURL)
	if err != nil {
		return nil, err
	}

	q := url.Values{"lang": {fastshareFreeLang}, "u": {id}, "r": {base64.StdEncoding.EncodeToString([]byte(rawURL))}}
	endpoint := r.baseURL + fastshareFreePath + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", fastshareUserAgent)

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, fastshareBodyLimit))
	if err != nil {
		return nil, err
	}

	// The busy and peak answers are a bare JS redirect. Full site pages also
	// mention both markers, so only a short body counts; otherwise a changed
	// page would defer the job forever without using attempts.
	location := resp.Header.Get("Location")
	redirect := location
	if len(body) <= fastshareRedirectBody {
		redirect += string(body)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrFileNotFound
	case resp.StatusCode >= 300 && resp.StatusCode < 400 && strings.Contains(location, fastshareLinkMarker):
		return r.downloadTarget(req.URL, location, rawURL, slug)
	case strings.Contains(redirect, fastsharePeakMarker):
		return nil, ErrFreeTierClosed
	case strings.Contains(redirect, fastshareBusyMarker):
		return nil, ErrSlotBusy
	}

	return nil, fmt.Errorf("fastshare_unexpected_response: status %d", resp.StatusCode)
}

func (r *fastshareResolver) downloadTarget(base *url.URL, location, pageURL, slug string) (*ResolvedTarget, error) {
	link, err := base.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("fastshare_bad_location: %w", err)
	}

	return &ResolvedTarget{
		Kind: "aria2",
		URL:  link.String(),
		Options: map[string]string{
			"max-connection-per-server": "1", "split": "1", "continue": "false", "always-resume": "false", "allow-overwrite": "true", "auto-file-renaming": "false",
		},
		Headers:  map[string]string{"Referer": pageURL, "User-Agent": fastshareUserAgent},
		Filename: slug,
	}, nil
}

func parseFastshareURL(rawURL string) (id, slug string, err error) {
	u, perr := url.Parse(rawURL)
	if perr != nil {
		return "", "", perr
	}
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	id = parts[0]
	if id == "" || strings.Trim(id, "0123456789") != "" {
		return "", "", errors.New(fastshareErrIDAbsent)
	}
	if len(parts) > 1 {
		if s, uerr := url.PathUnescape(parts[1]); uerr == nil {
			slug = s
		}
	}

	return id, slug, nil
}
