package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebHandler(t *testing.T) {
	for _, path := range []string{"/", "/anything"} {
		rec := httptest.NewRecorder()
		webHandler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		body := rec.Body.String()
		if !strings.Contains(body, "ssh -p 1337 jobs.hackclub.com") {
			t.Errorf("%s: missing ssh command", path)
		}
		if strings.Contains(body, "<style") || strings.Contains(body, "stylesheet") || strings.Contains(body, "style=") {
			t.Errorf("%s: page must not contain CSS", path)
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: wrong content type", path)
		}
	}
}
