package resolver

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const fastshareTestPage = "https://fastshare.cloud/35624600/srvmnzl-s01e01.zip"

func TestFastshareCanHandle(t *testing.T) {
	r := NewFastshareResolver()
	cases := map[string]bool{
		"https://fastshare.cloud/1/a.zip":     true,
		"https://www.fastshare.cloud/1/a.zip": true,
		"https://fastshare.cz/1/a.zip":        true,
		"https://www.fastshare.cz/1/a.zip":    true,
		"https://foofastshare.cz/1/a.zip":     false,
		"https://fastshare.cz.evil.com/1/a":   false,
		"https://webshare.cz/file/abc":        false,
		"not a url":                           false,
	}
	for in, want := range cases {
		if got := r.CanHandle(in); got != want {
			t.Errorf("CanHandle(%q) = %v, want %v", in, got, want)
		}
	}
}

func newFastshareTest(t *testing.T, h http.HandlerFunc) (*fastshareResolver, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(&hits, 1)
		h(w, req)
	}))
	t.Cleanup(srv.Close)

	return newFastshareResolver(srv.URL, srv.Client()), &hits
}

func TestFastshareResolveSuccess(t *testing.T) {
	r, _ := newFastshareTest(t, func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		want := base64.StdEncoding.EncodeToString([]byte(fastshareTestPage))
		if req.URL.Path != "/free/" || q.Get("u") != "35624600" || q.Get("r") != want || q.Get("lang") != "cs" {
			t.Errorf("bad request: %s", req.URL.String())
		}
		w.Header().Set("Location", "https://s15.fastshare.cloud/download_free.php?h=abc")
		w.WriteHeader(http.StatusFound)
	})

	got, err := r.Resolve(context.Background(), fastshareTestPage)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != "aria2" || got.URL != "https://s15.fastshare.cloud/download_free.php?h=abc" || got.Filename != "srvmnzl-s01e01.zip" {
		t.Fatalf("unexpected target: %+v", got)
	}
	if got.Headers["Referer"] != fastshareTestPage || got.Headers["User-Agent"] == "" {
		t.Errorf("headers: %v", got.Headers)
	}
	wantOpts := map[string]string{"max-connection-per-server": "1", "split": "1", "continue": "false", "always-resume": "false", "allow-overwrite": "true", "auto-file-renaming": "false"}
	for k, v := range wantOpts {
		if got.Options[k] != v {
			t.Errorf("option %s = %q, want %q", k, got.Options[k], v)
		}
	}
}

func TestFastshareResolveErrors(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    error
	}{
		{"busy", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<script>top.location.href='https://fastshare.cloud/free-stahovani';</script>"))
		}, ErrSlotBusy},
		{"peak body", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<script>top.location.href='/1/a#fs-trial';</script>"))
		}, ErrFreeTierClosed},
		{"peak location", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://fastshare.cloud/1/a#fs-trial")
			w.WriteHeader(http.StatusFound)
		}, ErrFreeTierClosed},
		{"busy redirect", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://fastshare.cloud/free-stahovani")
			w.WriteHeader(http.StatusFound)
		}, ErrSlotBusy},
		{"not found", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, ErrFileNotFound},
		{"not found page with markers", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(fastshareTestFullPage))
		}, ErrFileNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _ := newFastshareTest(t, c.handler)
			_, err := r.Resolve(context.Background(), fastshareTestPage)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
}

func TestFastshareResolveUnexpected(t *testing.T) {
	r, _ := newFastshareTest(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	_, err := r.Resolve(context.Background(), fastshareTestPage)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("err = %v, want error naming 500", err)
	}
	for _, e := range []error{ErrSlotBusy, ErrFreeTierClosed, ErrFileNotFound} {
		if errors.Is(err, e) {
			t.Fatalf("err must not be %v", e)
		}
	}
}

// A full site page links free-stahovani and carries fs-trial overlay JS; it
// must not be taken for the short busy or peak answers.
func TestFastshareResolveFullPageIsUnexpected(t *testing.T) {
	r, _ := newFastshareTest(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(fastshareTestFullPage)) })
	_, err := r.Resolve(context.Background(), fastshareTestPage)
	for _, e := range []error{ErrSlotBusy, ErrFreeTierClosed, nil} {
		if errors.Is(err, e) {
			t.Fatalf("err = %v, want unexpected-response error", err)
		}
	}
}

func TestFastshareResolveBadID(t *testing.T) {
	r, hits := newFastshareTest(t, func(http.ResponseWriter, *http.Request) {})
	_, err := r.Resolve(context.Background(), "https://fastshare.cloud/abc/x.zip")
	if err == nil || err.Error() != "fastshare_id_not_found" {
		t.Fatalf("err = %v", err)
	}
	if *hits != 0 {
		t.Fatal("server must not be hit")
	}
}

func TestFastshareRelativeLocation(t *testing.T) {
	r, _ := newFastshareTest(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/download_free.php?h=abc")
		w.WriteHeader(http.StatusFound)
	})
	got, err := r.Resolve(context.Background(), fastshareTestPage)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.URL, r.baseURL+"/download_free.php") {
		t.Errorf("relative Location not resolved: %s", got.URL)
	}
}

var fastshareTestFullPage = "<html><body>" + strings.Repeat("x", 2048) +
	"<a href='https://fastshare.cloud/free-stahovani'>free</a>" +
	"<script>if (location.hash !== '#fs-trial') return;</script></body></html>"
