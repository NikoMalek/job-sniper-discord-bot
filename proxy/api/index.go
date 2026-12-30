package handler

import (
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const defaultAllowedHosts = "www.chiletrabajos.cl,www.linkedin.com,cl.linkedin.com,*.computrabajo.com,firstjob.me,www.firstjob.me,www.getonbrd.com,www.trabajando.cl,freehire.me,www.bne.cl,www.laborum.cl,www.empleospublicos.cl"
const defaultPostAllowedHosts = "www.bne.cl,www.laborum.cl"

// proxyClient is reused across requests to share keep-alive connections and
// TLS sessions without storing cookies (Jar is nil).
var proxyClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	},
	CheckRedirect: checkRedirect,
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Hostname() == "" {
		return errors.New("invalid redirect URL")
	}
	if !isAllowedHost(req.URL.Hostname()) {
		return errors.New("redirect host not allowed")
	}
	if req.Method == http.MethodPost && !isPostAllowedHost(req.URL.Hostname()) {
		return errors.New("POST redirect not allowed for host")
	}
	if req.Method != http.MethodPost && !strings.EqualFold(req.URL.Hostname(), "www.empleospublicos.cl") {
		req.Header.Del("Referer")
	}
	return nil
}

func isHostInList(host, raw string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, "*.") {
			if strings.HasSuffix(host, entry[1:]) {
				return true
			}
		} else if host == entry {
			return true
		}
	}
	return false
}

func isAllowedHost(host string) bool {
	raw := os.Getenv("ALLOWED_HOSTS")
	if raw == "" {
		raw = defaultAllowedHosts
	}
	return isHostInList(host, raw)
}

func isPostAllowedHost(host string) bool {
	raw := os.Getenv("POST_ALLOWED_HOSTS")
	if raw == "" {
		raw = defaultPostAllowedHosts
	}
	return isHostInList(host, raw)
}

func Handler(w http.ResponseWriter, r *http.Request) {
	secret := os.Getenv("PROXY_SECRET")
	if secret != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Proxy-Token")), []byte(secret)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	targetURL := r.URL.Query().Get("url")
	if targetURL == "" {
		http.Error(w, "Missing url parameter", http.StatusBadRequest)
		return
	}

	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		http.Error(w, "Invalid url parameter", http.StatusBadRequest)
		return
	}
	if !isAllowedHost(parsed.Hostname()) {
		http.Error(w, "Host not allowed", http.StatusForbidden)
		return
	}

	method := http.MethodGet
	var body io.Reader
	switch r.Method {
	case "", http.MethodGet:
		method = http.MethodGet
	case http.MethodPost:
		if secret == "" {
			http.Error(w, "PROXY_SECRET is required for POST requests", http.StatusForbidden)
			return
		}
		if !isPostAllowedHost(parsed.Hostname()) {
			http.Error(w, "POST not allowed for host", http.StatusForbidden)
			return
		}
		method = http.MethodPost
		body = r.Body
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), method, targetURL, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if method == http.MethodPost && r.ContentLength > 0 {
		req.ContentLength = r.ContentLength
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	} else {
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && method == http.MethodPost {
		req.Header.Set("Content-Type", ct)
	}
	if method == http.MethodPost {
		for _, header := range []string{"X-Site-Id", "X-Pre-Session-Token", "Origin", "Referer"} {
			if value := r.Header.Get(header); value != "" {
				req.Header.Set(header, value)
			}
		}
	}
	req.Header.Set("Accept-Language", "es-CL,es;q=0.9,en;q=0.8")
	req.Header.Set("Sec-Ch-Ua", `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	if method == http.MethodPost {
		req.Header.Set("Sec-Fetch-Dest", "empty")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	} else {
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Site", "none")
		req.Header.Set("Upgrade-Insecure-Requests", "1")
		if strings.EqualFold(parsed.Hostname(), "www.empleospublicos.cl") {
			if referer := r.Header.Get("Referer"); strings.HasPrefix(referer, "https://www.empleospublicos.cl/") {
				req.Header.Set("Referer", referer)
			}
		}
	}

	resp, err := proxyClient.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
