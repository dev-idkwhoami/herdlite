package rustsite

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"herdlite/internal/state"
)

const StatusPath = "/.herdlite/rust-status"

func Listen(path string) (*net.UnixListener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, fmt.Errorf("Rust proxy requires a private socket directory at %s (mode 0700)", dir)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("Rust proxy socket path is not a socket: %s", path)
		}
		c, err := net.DialTimeout("unix", path, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return nil, fmt.Errorf("Rust proxy is already listening on %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
}

// Use a direct, fresh connection for each request. In particular, a failed
// connection must never trigger the transport's stale-connection retry rules.
var appTransport = &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
	DisableKeepAlives:     true,
	ResponseHeaderTimeout: time.Minute,
}

func (s *Supervisor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	domain := strings.ToLower(r.Host)
	project, linked, err := s.store.RustProjectByDomain(domain)
	if err != nil {
		http.Error(w, "HerdLite could not read the site's configuration.", http.StatusServiceUnavailable)
		return
	}
	if !linked {
		http.NotFound(w, r)
		return
	}
	if r.URL.Path == StatusPath {
		s.serveStatus(w, r, project)
		return
	}
	p, err := s.acquire(r.Context(), project)
	if err != nil {
		http.Error(w, "Rust site is unavailable.", http.StatusServiceUnavailable)
		return
	}
	defer s.release(p)

	navigation := isNavigation(r)
	if navigation {
		timer := time.NewTimer(s.splash)
		defer timer.Stop()
		select {
		case <-p.ready:
		case <-timer.C:
			select {
			case <-p.ready:
			default:
				s.showSplash(w, project, false)
				return
			}
		case <-r.Context().Done():
			return
		}
	} else {
		select {
		case <-p.ready:
		case <-r.Context().Done():
			return
		}
	}
	failed := p.result.err != nil || p.ctx.Err() != nil
	select {
	case <-p.offline:
		failed = true
	default:
	}
	if failed {
		if navigation {
			s.showSplash(w, project, true)
		} else {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Rust site did not start. See the site's HerdLite Rust log.", http.StatusServiceUnavailable)
		}
		return
	}

	target := &url.URL{Scheme: "http", Host: p.result.address}
	proxy := &httputil.ReverseProxy{
		Transport:     appTransport,
		FlushInterval: -1,
		Rewrite: func(req *httputil.ProxyRequest) {
			// This handler lives on the private nginx socket, not the debug
			// listener. nginx overwrites these forwarding headers.
			req.SetURL(target)
			req.Out.Host = project.Domain
			req.Out.URL.RawQuery = req.In.URL.RawQuery
			for _, name := range []string{"X-Forwarded-Host", "X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Real-IP"} {
				req.Out.Header.Del(name)
				if value := req.In.Header.Get(name); value != "" {
					req.Out.Header.Set(name, value)
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Could not reach the Rust site. See its HerdLite Rust log.", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func isNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet ||
		r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") ||
		r.Header.Get("X-Inertia") != "" || r.Header.Get("Upgrade") != "" {
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" && mode != "navigate" {
		return false
	}
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "document" && dest != "iframe" {
		return false
	}
	for _, accept := range strings.Split(r.Header.Get("Accept"), ",") {
		if strings.TrimSpace(strings.SplitN(accept, ";", 2)[0]) == "text/html" {
			return true
		}
	}
	return false
}

func (s *Supervisor) serveStatus(w http.ResponseWriter, r *http.Request, project state.Project) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	p := s.sites[project.Domain]
	s.mu.Unlock()
	if p == nil || p.ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	select {
	case <-p.offline:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	default:
	}
	select {
	case <-p.ready:
		if p.result.err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

const splashScript = `
const title = document.querySelector("h1");
const waiting = document.querySelector("#waiting");
const failure = document.querySelector("#failure");
const retry = document.querySelector("button");
function fail() {
  title.textContent = "Site did not start";
  waiting.hidden = true;
  failure.hidden = false;
}
retry.addEventListener("click", () => { retry.disabled = true; setTimeout(() => location.reload(), 1050); });
async function poll() {
  try {
    const response = await fetch("/.herdlite/rust-status", {cache: "no-store"});
    if (response.status === 204) { location.reload(); return; }
    if (response.status === 202) { setTimeout(poll, 300); return; }
  } catch (_) {}
  fail();
}
if (failure.hidden) setTimeout(poll, 300);
`

var splashTemplate = template.Must(template.New("splash").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>HerdLite · {{.Domain}}</title>
<style>
:root { color-scheme: light dark; font: 16px system-ui; }
body { display: grid; min-height: 95vh; place-items: center; margin: 0 1.25rem; }
main { width: min(100%, 31rem); }
small { opacity: .7; letter-spacing: .12em; text-transform: uppercase; }
h1 { margin: .55rem 0; font-size: clamp(1.7rem, 6vw, 2.4rem); }
p { line-height: 1.5; }
code { overflow-wrap: anywhere; }
button { font: inherit; padding: .45rem .8rem; cursor: pointer; }
</style>
<main><small>HerdLite · Laravel Rust</small>
<h1>{{if .Failed}}Site did not start{{else}}Starting {{.Domain}}…{{end}}</h1>
<p id="waiting" aria-live="polite" {{if .Failed}}hidden{{end}}>This page will open automatically when the app is ready.</p>
<div id="failure" aria-live="polite" {{if not .Failed}}hidden{{end}}>
<p>Check the Rust log at <code>{{.Log}}</code>{{if .ViteLog}} or the frontend log at <code>{{.ViteLog}}</code>{{end}} for details.</p>
<button type="button">Retry</button>
</div>
<noscript><p>Reload this page to try again.</p></noscript>
</main><script>` + splashScript + `</script></html>`))

var splashScriptHash = sha256.Sum256([]byte(splashScript))

func (s *Supervisor) showSplash(w http.ResponseWriter, project state.Project, failed bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(splashScriptHash[:])+"'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = splashTemplate.Execute(w, struct {
		Domain, Log, ViteLog string
		Failed               bool
	}{project.Domain, s.logPath(project), s.viteLogPath(project), failed})
}
