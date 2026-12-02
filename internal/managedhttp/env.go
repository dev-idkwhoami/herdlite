package managedhttp

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"herdlite/internal/state"
)

var ErrDatabaseReplacement = errors.New("existing .env has a different database URL or an endpoint override")

var dotenvLine = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z_][A-Za-z_0-9]*)[ \t]*=[ \t]*(.*)$`)

type EnvPlan struct {
	path     string
	before   []byte
	exists   bool
	mode     os.FileMode
	after    []byte
	NeedsKey bool
}

// PlanEnv does not write anything. In an existing .env, unknown database values must be
// confirmed before provisioning. The example is a template, never a live database choice.
func PlanEnv(dir, domain, database string, replaceDatabase bool) (EnvPlan, error) {
	return planEnv(dir, domain, database, "postgres", replaceDatabase)
}

func PlanProjectEnv(project state.Project, database string, replaceDatabase bool) (EnvPlan, error) {
	d, ok := drivers[project.Runtime]
	if !ok {
		return EnvPlan{}, fmt.Errorf("no managed HTTP driver for %q", project.Runtime)
	}
	return planEnv(project.Path, project.Domain, database, d.dbConnection, replaceDatabase)
}

func planEnv(dir, domain, database, connection string, replaceDatabase bool) (EnvPlan, error) {
	p := EnvPlan{path: filepath.Join(dir, ".env"), mode: 0o600}
	if info, err := os.Lstat(p.path); err == nil {
		if !info.Mode().IsRegular() {
			return p, fmt.Errorf("%s is not a regular file", p.path)
		}
		p.mode, p.exists = info.Mode().Perm(), true
		p.before, err = os.ReadFile(p.path)
		if err != nil {
			return p, err
		}
	} else if !os.IsNotExist(err) {
		return p, err
	}
	base := p.before
	if !p.exists {
		var err error
		base, err = os.ReadFile(filepath.Join(dir, ".env.example"))
		if err != nil && !os.IsNotExist(err) {
			return p, err
		}
	}
	values := map[string]string{"APP_URL": "https://" + domain}
	order := []string{"APP_URL"}
	if database != "" {
		dsn := (&url.URL{Scheme: "postgres", User: url.User("root"), Host: "127.0.0.1:5432", Path: "/" + database}).String()
		values["DB_CONNECTION"], values["DATABASE_URL"] = connection, dsn
		order = append(order, "DB_CONNECTION", "DATABASE_URL")
	}
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(base), "\r\n", "\n"), "\n"), "\n")
	if len(base) == 0 {
		lines = nil
	}
	seen := map[string]bool{}
	keyFound := false
	var quote byte
	for i, line := range lines {
		if quote != 0 {
			quote = unclosedQuote(quote, line)
			continue
		}
		match := dotenvLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		key, raw := match[1], match[2]
		if len(raw) != 0 && (raw[0] == '"' || raw[0] == '\'') {
			quote = unclosedQuote(raw[0], raw[1:])
		}
		value := dotenvValue(raw)
		if key == "APP_KEY" {
			keyFound = value != "" || quote != 0
		}
		if database != "" && connection == "" && key == "DB_CONNECTION" && p.exists && value != "" && !replaceDatabase {
			return p, ErrDatabaseReplacement
		}
		if database != "" && (key == "DB_WRITE_URL" || key == "DB_READ_HOSTS") {
			// These override the default endpoint. With explicit replacement
			// consent, remove the override so reads and writes both stay local.
			if p.exists && (value != "" || quote != 0) && !replaceDatabase {
				return p, ErrDatabaseReplacement
			}
			if quote != 0 {
				return p, fmt.Errorf("cannot safely change multiline %s in .env", key)
			}
			if value != "" {
				lines[i] = "# " + key + " removed by HerdLite for the local database"
			}
		}
		if replacement, ok := values[key]; ok {
			if key == "DATABASE_URL" && p.exists && value != "" && !sameDatabase(value, replacement) && !replaceDatabase {
				return p, ErrDatabaseReplacement
			}
			if quote != 0 {
				return p, fmt.Errorf("cannot safely change multiline %s in .env", key)
			}
			lines[i] = key + "=" + replacement
			seen[key] = true
		}
	}
	for _, key := range order {
		if !seen[key] {
			lines = append(lines, key+"="+values[key])
		}
	}
	if quote != 0 {
		return p, fmt.Errorf("unterminated quoted value in %s", p.path)
	}
	p.after = []byte(strings.Join(lines, "\n") + "\n")
	p.NeedsKey = !keyFound
	return p, nil
}

func unclosedQuote(quote byte, value string) byte {
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && quote == '"' {
			i++
		} else if value[i] == quote {
			return 0
		}
	}
	return quote
}

func dotenvValue(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if quote := raw[0]; quote == '\'' || quote == '"' {
		for i := 1; i < len(raw); i++ {
			if raw[i] == '\\' && quote == '"' {
				i++
			} else if raw[i] == quote {
				return raw[1:i]
			}
		}
	}
	for i, r := range raw {
		if r == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
			return strings.TrimSpace(raw[:i])
		}
	}
	return raw
}

func sameDatabase(value, target string) bool {
	a, err := url.Parse(value)
	if err != nil {
		return false
	}
	b, _ := url.Parse(target)
	port := a.Port()
	if port == "" {
		port = "5432"
	}
	_, hasPassword := a.User.Password()
	return (a.Scheme == "postgres" || a.Scheme == "postgresql") &&
		(a.Hostname() == "127.0.0.1" || a.Hostname() == "localhost") &&
		port == b.Port() && a.User.Username() == b.User.Username() && !hasPassword &&
		a.Path == b.Path && a.RawQuery == "" && a.Fragment == ""
}

func (p EnvPlan) Apply() error {
	current, err := os.ReadFile(p.path)
	if !((p.exists && err == nil && bytes.Equal(current, p.before)) || (!p.exists && os.IsNotExist(err))) {
		return fmt.Errorf("%s changed during setup; retry", p.path)
	}
	if p.exists && bytes.Equal(p.before, p.after) {
		return nil
	}
	if !p.exists {
		f, err := os.OpenFile(p.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, p.mode)
		if err != nil {
			return err
		}
		_, err = f.Write(p.after)
		return errors.Join(err, f.Close())
	}
	f, err := os.CreateTemp(filepath.Dir(p.path), ".herdlite-env-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(p.after); err != nil {
		f.Close()
		return err
	}
	if err := errors.Join(f.Chmod(p.mode), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p.path)
}
