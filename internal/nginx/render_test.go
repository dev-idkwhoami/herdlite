package nginx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"herdlite/internal/certs"
	"herdlite/internal/paths"
	"herdlite/internal/state"
)

func TestWriteBaseConfig(t *testing.T) {
	root := t.TempDir()
	manager := Manager{Paths: paths.Paths{
		NginxDir:      filepath.Join(root, "nginx"),
		NginxSitesDir: filepath.Join(root, "nginx", "sites"),
		LogDir:        filepath.Join(root, "logs"),
	}}

	configPath, err := manager.WriteBaseConfig()
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.Contains(content, filepath.Join(root, "nginx", "sites")+"/*.conf") {
		t.Fatalf("expected sites include in config, got:\n%s", content)
	}
	if !strings.Contains(content, "client_body_temp_path "+filepath.Join(root, "nginx", "temp", "client-body")+";") {
		t.Fatalf("expected user-owned nginx temp path in config, got:\n%s", content)
	}
	if !strings.Contains(content, "fastcgi_buffer_size 16k;") {
		t.Fatalf("expected global FastCGI response header buffer size in config, got:\n%s", content)
	}
	if !strings.Contains(content, "fastcgi_busy_buffers_size 16k;") {
		t.Fatalf("expected compatible global FastCGI busy buffer size in config, got:\n%s", content)
	}
}

func TestWriteSiteConfig(t *testing.T) {
	root := t.TempDir()
	manager := Manager{Paths: paths.Paths{
		NginxDir:      filepath.Join(root, "nginx"),
		NginxSitesDir: filepath.Join(root, "nginx", "sites"),
		LogDir:        filepath.Join(root, "logs"),
	}}
	project := state.Project{
		Name:   "app",
		Path:   filepath.Join(root, "app"),
		Domain: "app.test",
	}
	runtime := state.PHPRuntime{
		Version: "8.5.6",
		Prefix:  filepath.Join(root, "php", "8.5.6"),
	}
	cert := certs.SiteCert{
		Domain:   "app.test",
		CertPath: filepath.Join(root, "certs", "app.test.crt"),
		KeyPath:  filepath.Join(root, "certs", "app.test.key"),
	}

	path, err := manager.WriteSite(project, runtime, cert)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	expectedSocket := filepath.Join(root, "php", "8.5.6", "var", "run", "php-fpm.sock")
	if !strings.Contains(content, "server_name app.test;") {
		t.Fatalf("expected domain in config, got:\n%s", content)
	}
	if !strings.Contains(content, "root "+filepath.Join(root, "app", "public")+";") {
		t.Fatalf("expected public root in config, got:\n%s", content)
	}
	if !strings.Contains(content, "client_max_body_size 128m;") {
		t.Fatalf("expected upload body size limit in config, got:\n%s", content)
	}
	if !strings.Contains(content, "fastcgi_pass unix:"+expectedSocket+";") {
		t.Fatalf("expected PHP-FPM socket in config, got:\n%s", content)
	}
	if !strings.Contains(content, "include /etc/nginx/fastcgi_params;") {
		t.Fatalf("expected absolute fastcgi_params include in config, got:\n%s", content)
	}
	if !strings.Contains(content, "location ~ ^/livewire-[A-Za-z0-9_-]+/") {
		t.Fatalf("expected Livewire route in config, got:\n%s", content)
	}
}

func TestRemoveSiteConfig(t *testing.T) {
	root := t.TempDir()
	manager := Manager{Paths: paths.Paths{
		NginxSitesDir: filepath.Join(root, "nginx", "sites"),
	}}
	project := state.Project{
		Name:   "app",
		Domain: "app.test",
		Websocket: state.WebsocketSettings{
			Enabled: true,
			Domain:  "app-ws.test",
		},
	}
	if err := os.MkdirAll(manager.Paths.NginxSitesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{manager.SiteConfigPath(project), manager.WebsocketConfigPath(project)} {
		if err := os.WriteFile(path, []byte("config"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := manager.RemoveSite(project); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{manager.SiteConfigPath(project), manager.WebsocketConfigPath(project)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, got %v", path, err)
		}
	}
	if err := manager.RemoveSite(project); err != nil {
		t.Fatalf("expected missing configs to be ignored: %v", err)
	}
}

func TestWriteDebugSiteConfig(t *testing.T) {
	root := t.TempDir()
	manager := Manager{Paths: paths.Paths{
		NginxDir:      filepath.Join(root, "nginx"),
		NginxSitesDir: filepath.Join(root, "nginx", "sites"),
		LogDir:        filepath.Join(root, "logs"),
	}}

	path, err := manager.WriteDebugSite()
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if filepath.Base(path) != "debug.herdlite.test.conf" {
		t.Fatalf("expected dedicated debug site file, got %s", path)
	}
	if !strings.Contains(content, "server_name debug.herdlite.test;") {
		t.Fatalf("expected debug domain in config, got:\n%s", content)
	}
	if !strings.Contains(content, "proxy_pass http://127.0.0.1:7391;") {
		t.Fatalf("expected daemon proxy in config, got:\n%s", content)
	}
	if !strings.Contains(content, "proxy_set_header Upgrade $http_upgrade;") {
		t.Fatalf("expected websocket upgrade proxy headers, got:\n%s", content)
	}
}

func TestWriteManagedSiteConfig(t *testing.T) {
	root := t.TempDir()
	m := Manager{Paths: paths.Paths{RuntimeDir: root, NginxSitesDir: filepath.Join(root, "sites")}}
	project := state.Project{Name: "rust", Domain: "rust.test", HTTPBinary: "/tmp/compiled"}
	cert := certs.SiteCert{CertPath: "/tmp/example.crt", KeyPath: "/tmp/example.key"}
	path, err := m.WriteManagedSite(project, cert)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"server_name rust.test;", "http://unix:" + filepath.Join(root, "site-proxy", "http.sock") + ":", "X-Forwarded-Proto https;", "proxy_next_upstream off;"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %q in %s", want, data)
		}
	}
	if strings.Contains(string(data), "fastcgi_pass") || strings.Contains(string(data), "index.php") {
		t.Fatal("Rust site must not render PHP directives")
	}
	project.Domain = "bad.test; include /tmp/other.conf"
	if _, err := m.WriteManagedSite(project, cert); err == nil {
		t.Fatal("invalid domain was accepted")
	}
}
