package cli

import (
	"fmt"
	"os"

	"herdlite/internal/app"
	"herdlite/internal/buildinfo"
)

type handler func(*app.App, []string) int

type command struct {
	Name, Description string
	Run               handler
	Children          []command
	Hidden            bool
}

func Run(args []string) int {
	a, err := app.New(os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "herdlite: %v\n", err)
		return 1
	}
	if len(args) > 0 && (args[0] == "version" || args[0] == "--version") {
		fmt.Fprintf(a.Out, "herdlite %s (%s, %s)\n", buildinfo.Version, buildinfo.Commit, buildinfo.Date)
		return 0
	}
	return dispatch(a, "herdlite", allCommands(), nil, args)
}

func dispatch(a *app.App, prefix string, commands []command, fallback handler, args []string) int {
	if len(args) == 0 && fallback != nil {
		return fallback(a, nil)
	}
	if len(args) == 0 || hasHelp(args) || args[0] == "help" {
		printCommandHelp(a, prefix, commands)
		return 0
	}
	for _, cmd := range commands {
		if cmd.Name != args[0] {
			continue
		}
		if len(cmd.Children) != 0 {
			return dispatch(a, prefix+" "+cmd.Name, cmd.Children, cmd.Run, args[1:])
		}
		return cmd.Run(a, args[1:])
	}
	fmt.Fprintf(a.Err, "%s: unknown command %q\n", prefix, args[0])
	printCommandHelp(a, prefix, commands)
	return 1
}

func leaf(name, description string, run handler) command {
	return command{Name: name, Description: description, Run: run}
}

func hidden(name string, run handler) command {
	return command{Name: name, Run: run, Hidden: true}
}

func allCommands() []command {
	return []command{
		{Name: "site", Description: "link, move, and manage projects", Children: []command{
			leaf("link", "register a Laravel site", runLink),
			leaf("list", "list registered sites", runList),
			leaf("open", "open a site in the browser", runOpen),
			leaf("move", "change the path of a registered site", runMoveSite),
			leaf("unlink", "remove a site link", runUnlink),
			leaf("rebuild", "rebuild a managed app", runSiteRebuild),
			leaf("env", "apply project environment settings", runEnv),
			leaf("cleanup", "remove unused site certificates and databases", runPurge),
		}},
		{Name: "services", Description: "start, stop, and inspect local services", Children: []command{
			leaf("start", "start hosting services", runStart),
			leaf("stop", "stop hosting services", runStop),
			leaf("restart", "restart hosting services", runRestart),
			leaf("status", "show hosting service status", runServicesStatus),
			leaf("cleanup", "stop orphaned managed app processes", runManagedCleanup),
			leaf("postgres", "manage local PostgreSQL", runPostgres),
		}},
		{Name: "runtime", Description: "configure PHP and frontend tooling", Children: []command{
			leaf("php", "manage PHP versions and extensions", runPHP),
			leaf("node", "manage Node defaults and versions", runNode),
			leaf("composer", "manage Composer", runComposer),
			leaf("vite-runner", "view or choose the Vite runner", runViteRunner),
		}},
		{Name: "debug", Description: "open the dashboard or inspect captured mail", Run: runDebug, Children: []command{
			leaf("open", "open the debug dashboard", runDebug),
			leaf("mail", "inspect captured mail", runMail),
			leaf("launcher", "manage the desktop launcher", runApp),
		}},
		{Name: "system", Description: "install, update, and diagnose HerdLite", Children: []command{
			leaf("install", "set up system integration", runInstall),
			leaf("uninstall", "remove system integration", runUninstall),
			leaf("repair", "repair system integration", runRepair),
			leaf("doctor", "check system requirements", runDoctor),
			leaf("paths", "show state and log paths", runPaths),
			leaf("update", "update HerdLite or a managed component", runUpdate),
			leaf("dns-sync", "sync managed DNS records", runDNSSync),
			leaf("cert", "manage local certificates", runCert),
		}},
		leaf("link", "shortcut for site link", runLink),
		leaf("list", "shortcut for site list", runList),
		leaf("open", "shortcut for site open", runOpen),
		leaf("start", "shortcut for services start", runStart),
		hidden("unlink", runUnlink), hidden("purge", runPurge), hidden("env", runEnv),
		hidden("restart", runRestart), hidden("stop", runStop), hidden("rust", runRust),
		hidden("update", runUpdate), hidden("upgrade", runUpdate),
		hidden("nginx", componentUpdate("nginx")), hidden("dns", componentUpdate("dns")),
		hidden("self", componentUpdate("self")), hidden("postgres", runPostgres),
		hidden("php", runPHP), hidden("node", runNode), hidden("composer", runComposer),
		hidden("mail", runMail), hidden("app", runApp), hidden("paths", runPaths),
		hidden("install", runInstall), hidden("uninstall", runUninstall), hidden("repair", runRepair),
		hidden("doctor", runDoctor), hidden("cert", runCert),
		// Process entry points used by existing desktop, sudo and shell integration.
		hidden("daemon", runDaemon), hidden("shim", runShim), hidden("dns-sync", runDNSSync),
	}
}

func printCommandHelp(a *app.App, prefix string, commands []command) {
	fmt.Fprintf(a.Out, "Usage: %s <command> [args]\n\n", prefix)
	for _, cmd := range commands {
		if !cmd.Hidden {
			fmt.Fprintf(a.Out, "  %-13s %s\n", cmd.Name, cmd.Description)
		}
	}
	fmt.Fprintf(a.Out, "\nRun %s <command> --help for details.\n", prefix)
}

func hasHelp(args []string) bool {
	return len(args) > 0 && (args[0] == "-h" || args[0] == "--help")
}
