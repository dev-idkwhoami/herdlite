package cli

import (
	"context"
	"errors"
	"fmt"

	"herdlite/internal/app"
	"herdlite/internal/certs"
	"herdlite/internal/daemon"
	"herdlite/internal/managedhttp"
	"herdlite/internal/nginx"
	"herdlite/internal/postgres"
	"herdlite/internal/runtimes"
	"herdlite/internal/state"
)

func linkManaged(a *app.App, projectPath string, old *state.Project, opts state.ProjectOptions, replaceDatabase bool) error {
	ctx := context.Background()
	// The preview needs the runtime type, not a built executable.
	opts.HTTPBinary = "pending"
	project, err := a.Store.PreviewProject(projectPath, opts)
	if err != nil {
		return err
	}
	if err := nginx.ValidateManagedDomain(project.Domain); err != nil {
		return err
	}
	database := projectDatabaseName(project)
	env, err := managedEnvPlan(a, project, database, replaceDatabase)
	if err != nil {
		return err
	}

	runtime, _ := runtimes.Lookup(project.Runtime)
	fmt.Fprintf(a.Out, "Building Laravel %s site %s. The first build may take a while.\n", runtime.Label, project.Name)
	opts.HTTPBinary, err = managedhttp.BuildProject(ctx, project, a.Paths, a.Out)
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
		if err := managedhttp.GenerateKey(ctx, project.Path, opts.HTTPBinary, a.Out); err != nil {
			return fmt.Errorf("generate APP_KEY: %w", err)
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
	conf, err := nginxManager.WriteManagedSite(project, cert)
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
		if err := manager.EnsureSiteProxy(ctx); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.Out, "Linked %s\n  domain: https://%s\n  runtime: Laravel %s (on demand)\n  db: %s\n  config: %s\n", project.Name, project.Domain, runtime.Label, database, conf)
	if command := managedhttp.MigrationCommand(project.Runtime); command != "" {
		fmt.Fprintf(a.Out, "Run `%s` in the project when ready to apply migrations.\n", command)
	}
	return nil
}

func managedEnvPlan(a *app.App, project state.Project, database string, replaceDatabase bool) (managedhttp.EnvPlan, error) {
	plan, err := managedhttp.PlanProjectEnv(project, database, replaceDatabase)
	if !errors.Is(err, managedhttp.ErrDatabaseReplacement) {
		return plan, err
	}
	if !confirm(a, "Replace this site's existing database settings with its HerdLite PostgreSQL database?") {
		return plan, fmt.Errorf("database URL unchanged: %w", err)
	}
	return managedhttp.PlanProjectEnv(project, database, true)
}

// runRust keeps the old invocation working without maintaining a second implementation.
func runRust(a *app.App, args []string) int {
	return dispatch(a, "herdlite rust", []command{
		leaf("rebuild", "see herdlite site rebuild", runSiteRebuild),
		leaf("purge", "see herdlite services cleanup", runManagedCleanup),
		leaf("vite-runner", "see herdlite runtime vite-runner", runViteRunner),
	}, nil, args)
}

func runManagedCleanup(a *app.App, args []string) int {
	const usage = "Usage: herdlite services cleanup [--all]"
	if hasHelp(args) {
		fmt.Fprintln(a.Out, usage)
		return 0
	}
	all := len(args) == 1 && args[0] == "--all"
	if len(args) != 0 && !all {
		fmt.Fprintln(a.Err, usage)
		return 1
	}
	count, err := managedhttp.Purge(a.Paths, all)
	if err != nil {
		fmt.Fprintf(a.Err, "services cleanup: %v\n", err)
		return 1
	}
	if count == 0 {
		fmt.Fprintln(a.Out, "No matching HerdLite application or Vite process groups found.")
	} else {
		fmt.Fprintf(a.Out, "Stopped %d managed process group(s).\n", count)
	}
	return 0
}

func runSiteRebuild(a *app.App, args []string) int {
	const usage = "Usage: herdlite site rebuild [--p <path|name|domain>]"
	if hasHelp(args) {
		fmt.Fprintln(a.Out, usage)
		return 0
	}
	selector, rest, err := splitProjectSelector(args)
	if err != nil || len(rest) != 0 {
		fmt.Fprintln(a.Err, usage)
		return 1
	}
	project, err := resolveExistingProject(a, selector)
	if err == nil && !project.IsManagedHTTP() {
		err = fmt.Errorf("%s is not a managed HTTP site", project.Name)
	}
	if err == nil {
		var binary string
		binary, err = managedhttp.BuildProject(context.Background(), project, a.Paths, a.Out)
		if err == nil {
			err = a.Store.SetHTTPBinary(project, binary)
		}
	}
	if err != nil {
		fmt.Fprintf(a.Err, "site rebuild: %v\n", err)
		return 1
	}
	fmt.Fprintf(a.Out, "Built %s. Visit https://%s to run the new build.\n", project.Name, project.Domain)
	return 0
}

func runViteRunner(a *app.App, args []string) int {
	const usage = "Usage: herdlite runtime vite-runner [bun|npm]"
	if hasHelp(args) {
		fmt.Fprintln(a.Out, usage)
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintln(a.Err, usage)
		return 1
	}
	if len(args) == 1 {
		if err := managedhttp.SetViteRunner(a.Store, args[0]); err != nil {
			fmt.Fprintf(a.Err, "runtime vite-runner: %v\n", err)
			return 1
		}
		fmt.Fprintf(a.Out, "Vite runner set to %s. It applies the next time a managed Vite process starts.\n", args[0])
		return 0
	}
	runner, err := managedhttp.ViteRunner(a.Store)
	if err != nil {
		fmt.Fprintf(a.Err, "runtime vite-runner: %v\n", err)
		return 1
	}
	fmt.Fprintln(a.Out, runner)
	return 0
}
