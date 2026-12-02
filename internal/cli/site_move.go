package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"herdlite/internal/app"
	"herdlite/internal/nginx"
	"herdlite/internal/runtimes"
	"herdlite/internal/services"
)

func runMoveSite(a *app.App, args []string) int {
	const usage = "Usage: herdlite site move [--p <name|domain>] <new-directory>"
	if hasHelp(args) {
		fmt.Fprintln(a.Out, usage)
		return 0
	}
	selector, rest, err := splitProjectSelector(args)
	if err != nil || len(rest) != 1 {
		fmt.Fprintln(a.Err, usage)
		return 1
	}
	if err := moveSite(a, selector, rest[0]); err != nil {
		fmt.Fprintf(a.Err, "site move: %v\n", err)
		return 1
	}
	return 0
}

func moveSite(a *app.App, selector projectSelector, destination string) error {
	project, err := resolveExistingProject(a, selector)
	if err != nil {
		return err
	}
	destination, err = filepath.Abs(expandHome(destination))
	if err != nil {
		return err
	}
	definition, ok := runtimes.Lookup(project.Runtime)
	if !ok {
		return fmt.Errorf("unsupported runtime %q", project.Runtime)
	}
	if _, err := os.Stat(filepath.Join(destination, definition.Entrypoint)); err != nil {
		return err
	}
	if other, linked, err := a.Store.ProjectByPath(destination); err != nil {
		return err
	} else if linked && other.Name != project.Name {
		return fmt.Errorf("destination is already linked as %s", other.Name)
	}
	hosting := services.HostingManager{Paths: a.Paths, Store: a.Store, Out: a.Out}
	next := project
	next.Path = destination
	if err := hosting.RenderSite(next); err != nil {
		return err
	}
	if _, err := a.Store.MoveProject(project, destination); err != nil {
		return errors.Join(err, hosting.RenderSite(project))
	}
	ng := nginx.Manager{Paths: a.Paths}
	if _, err := ng.ReloadIfRunning(context.Background()); err != nil {
		return fmt.Errorf("path updated to %s, but nginx reload failed: %w", destination, err)
	}
	fmt.Fprintf(a.Out, "Moved %s to %s\n", project.Name, destination)
	return nil
}
