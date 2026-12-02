// Package runtimes describes supported project types without running tools.
package runtimes

import "fmt"

type ID string

const (
	PHP  ID = "laravel-php"
	Rust ID = "laravel-rust"
	Go   ID = "laravel-go"
)

type Transport string

const (
	FastCGI     Transport = "fastcgi"
	ManagedHTTP Transport = "managed-http"
)

type Definition struct {
	ID                ID
	Label, Entrypoint string
	Transport         Transport
}

// Add new runtimes here and register their implementation in the matching
// serving layer. Project storage and CLI routing depend only on this metadata.
var definitions = []Definition{
	{PHP, "PHP", "public/index.php", FastCGI},
	{Rust, "Rust", "Cargo.toml", ManagedHTTP},
	{Go, "Go", "go.mod", ManagedHTTP},
}

func Lookup(id ID) (Definition, bool) {
	for _, d := range definitions {
		if d.ID == id {
			return d, true
		}
	}
	return Definition{}, false
}

func Parse(name string) (ID, error) {
	for _, d := range definitions {
		if name == string(d.ID) || "laravel-"+name == string(d.ID) {
			return d.ID, nil
		}
	}
	return "", fmt.Errorf("unknown runtime %q", name)
}
