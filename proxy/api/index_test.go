package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHandlerAuthAndInputValidation(t *testing.T) {
	t.Setenv("ALLOWED_HOSTS", "")
	t.Setenv("POST_ALLOWED_HOSTS", "")

	t.Run("rejects wrong token when secret is set", func(t *testing.T) {
		t.Setenv("PROXY_SECRET", "top-secret")
		req := httptest.NewRequest(http.MethodGet, "/?url=https://www.linkedin.com/jobs", nil)
		req.Header.Set("X-Proxy-Token", "wrong")
		rec := httptest.NewRecorder()

		Handler(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
		}
	})

	t.Run("rejects missing and invalid url", func(t *testing.T) {
		t.Setenv("PROXY_SECRET", "")
		for _, target := range []string{
			"/",
			"/?url=ftp://www.linkedin.com/jobs",
			"/?url=file:///etc/passwd",
			"/?url=not-a-url",
		} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			Handler(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("target %q status = %d, want %d", target, rec.Code, http.StatusBadRequest)
			}
		}
	})

	t.Run("rejects disallowed host", func(t *testing.T) {
		t.Setenv("PROXY_SECRET", "")
		req := httptest.NewRequest(http.MethodGet, "/?url=https://evil.example/secret", nil)
		rec := httptest.NewRecorder()
		Handler(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Host not allowed") {
			t.Fatalf("status = %d body = %q, want 403 Host not allowed", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects POST without secret", func(t *testing.T) {
		t.Setenv("PROXY_SECRET", "")
		req := httptest.NewRequest(http.MethodPost, "/?url=https://www.bne.cl/api", strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		Handler(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "PROXY_SECRET is required") {
			t.Fatalf("status = %d body = %q, want 403 PROXY_SECRET is required", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects POST to non-POST allowed host", func(t *testing.T) {
		t.Setenv("PROXY_SECRET", "top-secret")
		req := httptest.NewRequest(http.MethodPost, "/?url=https://www.linkedin.com/jobs", strings.NewReader("{}"))
		req.Header.Set("X-Proxy-Token", "top-secret")
		rec := httptest.NewRecorder()
		Handler(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "POST not allowed") {
			t.Fatalf("status = %d body = %q, want 403 POST not allowed", rec.Code, rec.Body.String())
		}
	})

	t.Run("rejects unsupported HTTP method", func(t *testing.T) {
		t.Setenv("PROXY_SECRET", "top-secret")
		req := httptest.NewRequest(http.MethodDelete, "/?url=https://www.linkedin.com/jobs", nil)
		req.Header.Set("X-Proxy-Token", "top-secret")
		rec := httptest.NewRecorder()
		Handler(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
	})
}

func TestHandlerForwardsRequestsAndReusesSharedClient(t *testing.T) {
	if proxyClient == nil || proxyClient.Transport == nil {
		t.Fatal("proxyClient and its Transport must be initialized")
	}
	if proxyClient.Transport == http.DefaultTransport {
		t.Fatal("proxyClient must use a dedicated Transport, not http.DefaultTransport")
	}
	if proxyClient.Timeout != 15*time.Second {
		t.Fatalf("proxyClient.Timeout = %v, want 15s", proxyClient.Timeout)
	}
	t.Cleanup(proxyClient.CloseIdleConnections)

	var mu sync.Mutex
	var remoteAddrs []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		remoteAddrs = append(remoteAddrs, r.RemoteAddr)
		mu.Unlock()
		if r.URL.Path == "/redirect-disallowed" {
			http.Redirect(w, r, "https://evil.example/blocked", http.StatusFound)
			return
		}
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(r.Header.Get("X-Site-Id") + ":" + string(body)))
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	}))
	defer upstream.Close()

	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	t.Setenv("PROXY_SECRET", "top-secret")
	t.Setenv("ALLOWED_HOSTS", parsed.Hostname())
	t.Setenv("POST_ALLOWED_HOSTS", parsed.Hostname())

	// Two consecutive GET requests should reuse the pooled TCP connection.
	for _, path := range []string{"/one", "/two"} {
		target := url.QueryEscape(upstream.URL + path)
		req := httptest.NewRequest(http.MethodGet, "/?url="+target, nil)
		req.Header.Set("X-Proxy-Token", "top-secret")
		rec := httptest.NewRecorder()
		Handler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, rec.Code)
		}
		if got, want := rec.Body.String(), "ok:"+path; got != want {
			t.Fatalf("GET %s body = %q, want %q", path, got, want)
		}
	}
	mu.Lock()
	gotAddrs := append([]string(nil), remoteAddrs...)
	mu.Unlock()
	if len(gotAddrs) != 2 || gotAddrs[0] != gotAddrs[1] {
		t.Fatalf("expected pooled keep-alive reuse across GETs, got remoteAddrs = %v", gotAddrs)
	}

	// End-to-end redirect to disallowed host must fail closed via proxyClient.CheckRedirect.
	redirTarget := url.QueryEscape(upstream.URL + "/redirect-disallowed")
	redirReq := httptest.NewRequest(http.MethodGet, "/?url="+redirTarget, nil)
	redirReq.Header.Set("X-Proxy-Token", "top-secret")
	redirRec := httptest.NewRecorder()
	Handler(redirRec, redirReq)
	if redirRec.Code != http.StatusBadGateway || !strings.Contains(redirRec.Body.String(), "redirect host not allowed") {
		t.Fatalf("disallowed redirect status = %d body = %q, want 502 with 'redirect host not allowed'", redirRec.Code, redirRec.Body.String())
	}

	// POST forwarding preserves body and allowlisted headers.
	postTarget := url.QueryEscape(upstream.URL + "/search")
	postReq := httptest.NewRequest(http.MethodPost, "/?url="+postTarget, strings.NewReader(`{"q":"go"}`))
	postReq.Header.Set("X-Proxy-Token", "top-secret")
	postReq.Header.Set("X-Site-Id", "site-1")
	postReq.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	Handler(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", postRec.Code)
	}
	if got, want := postRec.Body.String(), `site-1:{"q":"go"}`; got != want {
		t.Fatalf("POST body = %q, want %q", got, want)
	}

	// Concurrent requests through the shared client must complete cleanly.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			target := url.QueryEscape(upstream.URL + "/concurrent")
			req := httptest.NewRequest(http.MethodGet, "/?url="+target, nil)
			req.Header.Set("X-Proxy-Token", "top-secret")
			rec := httptest.NewRecorder()
			Handler(rec, req)
			if rec.Code != http.StatusOK || rec.Body.String() != "ok:/concurrent" {
				t.Errorf("concurrent GET status=%d body=%q", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
}

func TestCheckRedirectRules(t *testing.T) {
	t.Setenv("ALLOWED_HOSTS", "")
	t.Setenv("POST_ALLOWED_HOSTS", "")

	req := func(method, rawURL string) *http.Request {
		r, err := http.NewRequest(method, rawURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", rawURL, err)
		}
		return r
	}

	t.Run("stops after 10 redirects", func(t *testing.T) {
		via := make([]*http.Request, 10)
		if err := checkRedirect(req(http.MethodGet, "https://www.linkedin.com/jobs"), via); err == nil {
			t.Fatal("expected error at 10 redirects, got nil")
		}
	})

	t.Run("rejects invalid scheme", func(t *testing.T) {
		if err := checkRedirect(req(http.MethodGet, "ftp://www.linkedin.com/jobs"), nil); err == nil {
			t.Fatal("expected error for ftp redirect, got nil")
		}
	})

	t.Run("rejects disallowed host", func(t *testing.T) {
		if err := checkRedirect(req(http.MethodGet, "https://evil.example/steal"), nil); err == nil {
			t.Fatal("expected error for disallowed host, got nil")
		}
	})

	t.Run("enforces POST allowlist on redirects", func(t *testing.T) {
		if err := checkRedirect(req(http.MethodPost, "https://www.linkedin.com/jobs"), nil); err == nil {
			t.Fatal("expected error for POST redirect to non-POST host, got nil")
		}
		if err := checkRedirect(req(http.MethodPost, "https://www.bne.cl/next"), nil); err != nil {
			t.Fatalf("POST redirect to bne.cl failed: %v", err)
		}
	})

	t.Run("strips Referer except empleospublicos", func(t *testing.T) {
		r1 := req(http.MethodGet, "https://cl.computrabajo.com/trabajo")
		r1.Header.Set("Referer", "https://example.test/from")
		if err := checkRedirect(r1, nil); err != nil {
			t.Fatalf("redirect to computrabajo failed: %v", err)
		}
		if got := r1.Header.Get("Referer"); got != "" {
			t.Fatalf("Referer = %q, want stripped", got)
		}

		r2 := req(http.MethodGet, "https://www.empleospublicos.cl/convocatoria")
		r2.Header.Set("Referer", "https://www.empleospublicos.cl/listado")
		if err := checkRedirect(r2, nil); err != nil {
			t.Fatalf("redirect to empleospublicos failed: %v", err)
		}
		if got := r2.Header.Get("Referer"); got != "https://www.empleospublicos.cl/listado" {
			t.Fatalf("Referer = %q, want preserved", got)
		}
	})
}
