package main

import (
	"context"
	"errors"
	"io"
	"os"

	"pellets/internal/app"
	"pellets/internal/cli"
	"pellets/internal/discovery"
	"pellets/internal/domain"
	"pellets/internal/storage"
	"pellets/internal/storage/sqlite"
	"pellets/internal/webui"
)

var version = "dev"

func main() {
	initializer := app.DatabaseInitializer{
		Path: discovery.DatabasePath,
		Open: func(ctx context.Context, path string) (app.DatabaseHandle, error) {
			return sqlite.Open(ctx, path)
		},
		GitSafety: discovery.GitSafety{},
	}
	projectManager := app.ProjectManager{
		Discover: app.ProjectDiscovery{
			FindGitIdentity: discovery.FindGitIdentity,
			FindDatabase: func(workingDirectory string) (app.Database, error) {
				database, err := discovery.FindDatabase(workingDirectory)
				return app.Database{Root: database.Root, Path: database.Path}, err
			},
			NormalizePath: discovery.NormalizeLocalPath,
			ResolvePath:   discovery.ResolveLocalPath,
			PathExists:    discovery.PathExists,
		},
		Initialize: initializer.Init,
		Open: func(ctx context.Context, path string) (storage.ProjectDatabase, error) {
			return sqlite.OpenProjectDatabase(ctx, path)
		},
		GitSafety: discovery.GitSafety{},
	}
	pelletManager := app.PelletManager{
		Projects: projectManager,
		Open: func(ctx context.Context, path string) (storage.PelletRepository, error) {
			return sqlite.OpenPelletRepository(ctx, path)
		},
	}
	memoryManager := app.MemoryManager{
		Projects: projectManager,
		Open: func(ctx context.Context, path string) (storage.MemoryRepository, error) {
			return sqlite.OpenMemoryRepository(ctx, path)
		},
	}
	groupManager := app.GroupManager{
		Projects: projectManager,
		Open: func(ctx context.Context, path string) (storage.GroupRepository, error) {
			return sqlite.OpenGroupRepository(ctx, path)
		},
	}
	transferManager := app.TransferManager{
		Projects: projectManager,
		Open: func(ctx context.Context, path string) (storage.TransferExporter, error) {
			return sqlite.OpenTransferExporter(ctx, path)
		},
		OpenImporter: func(ctx context.Context, path string) (storage.TransferImporter, error) {
			return sqlite.OpenTransferImporter(ctx, path)
		},
		OpenApplier: func(ctx context.Context, path string) (storage.TransferApplier, error) {
			return sqlite.OpenTransferApplier(ctx, path)
		},
		WriteFile: sqlite.WriteTransferFile,
		ReadFile:  sqlite.ReadTransferFile,
	}
	webRunner := webui.Runner{
		OpenApplication: func(ctx context.Context, databaseRoot, databasePath, workingDirectory string) (*app.WebApplication, error) {
			database := app.Database{Root: databaseRoot, Path: databasePath}
			var current *storage.ResolvedProject
			resolved, resolveErr := projectManager.ResolveCurrent(ctx, database, workingDirectory)
			if resolveErr == nil {
				current = &resolved
			} else {
				code := domain.PublicError(resolveErr).Code
				if code != "git_repository_not_found" && code != "project_not_registered" && code != "workspace_not_registered" {
					return nil, resolveErr
				}
			}
			writer, err := sqlite.OpenWebWriter(ctx, databasePath)
			if err != nil {
				return nil, err
			}
			reader, err := sqlite.OpenWebReader(ctx, databasePath)
			if err != nil {
				_ = writer.Close()
				return nil, err
			}
			return &app.WebApplication{Reader: reader, Writer: writer, Current: current}, nil
		},
		OpenMonitor: func(ctx context.Context, databasePath string) (webui.Monitor, error) {
			return sqlite.OpenDataVersionMonitor(ctx, databasePath)
		},
		OpenBrowser: webui.OpenDefaultBrowser,
	}
	skillInstaller := app.SkillInstaller{
		FindGitRoot: discovery.FindGitRoot,
		UserHomeDir: os.UserHomeDir,
	}
	commands := []cli.Command{
		cli.InitDBCommand(initializer),
		cli.ProjectCommand(projectManager),
		cli.WorkspaceCommand(projectManager),
		cli.GroupCommand(groupManager),
		cli.AddCommand(pelletManager),
		cli.MoveCommand(pelletManager),
		cli.ListCommand(pelletManager),
		cli.SearchCommand(pelletManager),
		cli.PurgeCommand(pelletManager),
		cli.ExportCommand(transferManager),
		cli.ImportCommand(transferManager),
		cli.ShowCommand(pelletManager),
		cli.EditCommand(pelletManager),
		cli.NextCommand(pelletManager),
		cli.StartCommand(pelletManager),
		cli.StartNextCommand(pelletManager),
		cli.ReleaseCommand(pelletManager),
		cli.CloseCommand(pelletManager),
		cli.ReopenCommand(pelletManager),
		cli.DeferCommand(pelletManager),
		cli.MemoryCommand(memoryManager),
		cli.SkillCommand(skillInstaller),
		cli.ServerCommand(func(ctx context.Context, invocation cli.Invocation, options cli.ServerOptions, stdout, stderr io.Writer) error {
			if invocation.Database == nil {
				return errors.New("server command database discovery did not run")
			}
			return webRunner.Run(ctx, webui.Options{
				DatabaseRoot: invocation.Database.Root, DatabasePath: invocation.Database.Path, WorkingDirectory: invocation.WorkingDirectory,
				InitialProject: invocation.Globals.Project, Port: options.Port, RetryPort: options.RetryPort, NoOpen: options.NoOpen,
				Stdout: stdout, Stderr: stderr, Development: version == "dev",
			})
		}),
	}
	application := cli.New(version, commands...).WithCurrentWorkspaceBootstrap(
		func(ctx context.Context, workingDirectory string) (discovery.Database, error) {
			return discovery.WithDatabaseBinding(ctx, workingDirectory, func() (discovery.Database, error) {
				database, err := projectManager.BootstrapCurrent(ctx, workingDirectory)
				return discovery.Database{Root: database.Root, Path: database.Path}, err
			})
		},
	)
	os.Exit(application.Run(os.Args[1:], os.Stdout, os.Stderr))
}
