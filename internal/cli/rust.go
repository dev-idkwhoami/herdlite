package cli

import (
	"context"
	"errors"
	"fmt"

	"herdlite/internal/app"
	"herdlite/internal/certs"
	"herdlite/internal/daemon"
	"herdlite/internal/nginx"
	"herdlite/internal/postgres"
	"herdlite/internal/rustsite"
	"herdlite/internal/state"
)

func linkRust(a *app.App, projectPath string, old *state.Project, opts state.ProjectOptions, replaceDatabase bool) error {
	ctx := context.Background()
	// The preview needs the runtime type, not a built executable.
	opts.RustBinary = "pending"
	project, err := a.Store.PreviewProject(projectPath, opts)
	if err != nil {
		return err
	}
	if err := nginx.ValidateRustDomain(project.Domain); err != nil {
		return err
	}
	database := projectDatabaseName(project)
	env, err := rustEnvPlan(a, project, database, replaceDatabase)
	if err != nil {
		return err
	}

	fmt.Fprintf(a.Out, "Building Laravel Rust site %s. The first Cargo build may take a while.\n", project.Name)
	opts.RustBinary, err = rustsite.Build(ctx, project.Path, a.Out)
	if err != nil {
		return err
	}
	if err := (postgres.Manager{Paths: a.Paths, Out: a.Out}).EnsureDatabase(ctx, database); err != nil {
		return fmt.Errorf("create project database: %w", err)
	}
	if err := env.Apply(); err != nil {
		return fmt.Errorf("update .env: %w", err)
	}
	if env.NeedsKey {
		if err := rustsite.GenerateKey(ctx, project.Path, opts.RustBinary, a.Out); err != nil {
			return fmt.Errorf("generate Laravel Rust APP_KEY: %w", err)
		}
	}

	cert, err := (certs.Manager{Paths: a.Paths}).EnsureSite(project.Domain)
	if err != nil {
		return fmt.Errorf("site cert: %w", err)
	}
	project, err = a.Store.AddProjectWithOptions(projectPath, opts)
	if err != nil {
		return err
	}
	if err := a.Store.RecordProjectResource(project, database); err != nil {
		return err
	}
	if old != nil && old.Name != project.Name {
		if err := a.Store.OrphanProjectResource(old.Name); err != nil {
			return err
		}
	}
	nginxManager := nginx.Manager{Paths: a.Paths}
	conf, err := nginxManager.WriteRustSite(project, cert)
	if err != nil {
		return err
	}
	if old != nil && old.Domain != project.Domain {
		if err := nginxManager.RemoveSite(*old); err != nil {
			return err
		}
	}
	if _, err := nginxManager.WriteBaseConfig(); err != nil {
		return err
	}
	if reloaded, err := nginxManager.ReloadIfRunning(ctx); err != nil {
		return err
	} else if reloaded {
		manager := daemon.Manager{Paths: a.Paths, Store: a.Store, Out: a.Out}
		if err := manager.EnsureRustProxy(ctx); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.Out, "Linked %s\n  domain: https://%s\n  runtime: Laravel Rust (on demand)\n  db: %s\n  config: %s\n", project.Name, project.Domain, database, conf)
	fmt.Fprintln(a.Out, "Run `cargo run -- migrate` in the project when ready to apply migrations.")
	return nil
}

func rustEnvPlan(a *app.App, project state.Project, database string, replaceDatabase bool) (rustsite.EnvPlan, error) {
	plan, err := rustsite.PlanEnv(project.Path, project.Domain, database, replaceDatabase)
	if !errors.Is(err, rustsite.ErrDatabaseReplacement) {
		return plan, err
	}
	if !confirm(a, "Replace this site's existing database settings with its HerdLite PostgreSQL database?") {
		return plan, fmt.Errorf("database URL unchanged: %w", err)
	}
	return rustsite.PlanEnv(project.Path, project.Domain, database, true)
}

func runRust(a *app.App, args []string) int {
	const usage = "Usage: herdlite rust rebuild [--p <path|name|domain>]\n       herdlite rust purge [--all]"
	if len(args) == 0 || hasHelp(args) {
		fmt.Fprintln(a.Out, usage)
		return 0
	}
	if args[0] == "purge" {
		if hasHelp(args[1:]) {
			fmt.Fprintln(a.Out, "Usage: herdlite rust purge [--all]")
			return 0
		}
		all := len(args) == 2 && args[1] == "--all"
		if len(args) != 1 && !all {
			fmt.Fprintln(a.Err, "Usage: herdlite rust purge [--all]")
			return 1
		}
		count, err := rustsite.Purge(a.Paths, all)
		if err != nil {
			fmt.Fprintf(a.Err, "rust purge: %v\n", err)
			return 1
		}
		if count == 0 {
			fmt.Fprintln(a.Out, "No matching HerdLite Rust or Vite process groups found.")
		} else {
			fmt.Fprintf(a.Out, "Stopped %d HerdLite Rust/Vite process group(s).\n", count)
		}
		return 0
	}
	if args[0] != "rebuild" {
		fmt.Fprintln(a.Err, usage)
		return 1
	}
	if hasHelp(args[1:]) {
		fmt.Fprintln(a.Out, "Usage: herdlite rust rebuild [--p <path|name|domain>]")
		return 0
	}
	selector, rest, err := splitProjectSelector(args[1:])
	if err != nil || len(rest) != 0 {
		fmt.Fprintln(a.Err, usage)
		return 1
	}
	project, err := resolveExistingProject(a, selector)
	if err == nil && !project.IsRust() {
		err = fmt.Errorf("%s is not a Laravel Rust site", project.Name)
	}
	if err == nil {
		var binary string
		binary, err = rustsite.Build(context.Background(), project.Path, a.Out)
		if err == nil {
			err = a.Store.SetRustBinary(project, binary)
		}
	}
	if err != nil {
		fmt.Fprintf(a.Err, "rust rebuild: %v\n", err)
		return 1
	}
	fmt.Fprintf(a.Out, "Built %s. Visit https://%s to run the new build.\n", project.Name, project.Domain)
	return 0
}
