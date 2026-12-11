package apps

// Binary apps run a compiled executable, either supervised on the host like a
// Go app (ServeCommand, all of which lives in the host-app code paths) or
// inside busybox (ServeContainer, this file). The container form exists for
// what a host process cannot do: join another app's private network to reach
// its database, and run a Linux build on a host that is not Linux.
//
// Neither form builds anything for a container: CI builds the executable and
// uploads it (PushDeploy), and a deploy is a file swap plus a recreate.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xdev/internal/runtime"
	"xdev/internal/store"
	"xdev/internal/templates"
)

// layoutBinaryContainer writes a container binary's _/compose.yml, _/.env and
// app/ (empty, or the uploaded build), and sets its port and compose path.
func (s *Service) layoutBinaryContainer(app *store.App, opts *CreateOpts, proj store.Project, appDir string) error {
	joins, err := s.joinNetworks(*app, proj, opts.JoinApp)
	if err != nil {
		return err
	}
	ports, err := s.appPorts(1, opts.Port)
	if err != nil {
		return err
	}
	underscore := filepath.Join(appDir, "_")
	content := filepath.Join(appDir, "app")
	for _, d := range []string{underscore, content} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	discard := func() { os.RemoveAll(appDir) }

	app.StartCmd = strings.TrimSpace(opts.StartCmd)
	if app.StartCmd == "" {
		app.StartCmd = defaultBinaryStartCmd
	}
	// The database: none, on the shared server (its own or another app's), or
	// a MariaDB of its own in this stack.
	var conn dbConn
	var rootPass string
	switch opts.DBMode {
	case store.DBShared, store.DBExternal:
		if conn, err = s.binaryDB(app, opts, proj); err != nil {
			discard()
			return err
		}
	case store.DBDedicated:
		app.DBMode = store.DBDedicated
		conn = dbConn{Host: "db", Port: "3306", Name: "app", User: "app", Pass: randHex(16)}
		rootPass = randHex(16)
		if err := os.MkdirAll(filepath.Join(appDir, "_volumes", "mysql"), 0o755); err != nil {
			discard()
			return err
		}
	}
	composeStr, err := templates.RenderCompose(store.TypeBinary, templates.Data{
		ProjectSlug: proj.Slug,
		NetworkName: proj.NetworkName,
		AppSlug:     app.Slug,
		AppType:     store.TypeBinary,
		Env:         proj.Environment,
		HostPort:    ports[0],
		CPULimit:    opts.CPULimit,
		MemLimit:    opts.MemLimit,
		// $ is compose's interpolation character: $$ hands a literal $PORT to sh.
		StartCmd:     strings.ReplaceAll(app.StartCmd, "$", "$$"),
		JoinNetworks: joins,
		SharedDB:     opts.DBMode == store.DBShared,
		Dedicated:    opts.DBMode == store.DBDedicated,
		DBName:       conn.Name,
		DBPass:       conn.Pass,
		DBRootPass:   rootPass,
	})
	if err != nil {
		discard()
		return err
	}
	composePath := filepath.Join(underscore, "compose.yml")
	if err := os.WriteFile(composePath, []byte(composeStr), 0o644); err != nil {
		discard()
		return err
	}
	// env_file must exist or compose refuses to start.
	env := ""
	if conn.Name != "" {
		env = conn.envBlock()
	}
	if err := os.WriteFile(filepath.Join(underscore, ".env"), []byte(env), 0o600); err != nil {
		discard()
		return err
	}
	if opts.Upload != nil {
		if err := extractUpload(opts.Upload, content); err != nil {
			discard()
			return fmt.Errorf("unpack the uploaded build: %w", err)
		}
	}
	app.Port = ports[0]
	app.CPULimit = opts.CPULimit
	app.MemLimit = opts.MemLimit
	app.ComposePath = composePath
	return nil
}

// joinNetworks names the private network of the app a container binary asked
// to join: <project>_<app>_internal, the network a templated stack's services
// (db, redis) sit on. It must exist now — compose would otherwise fail at
// start, after the app row is written.
func (s *Service) joinNetworks(app store.App, proj store.Project, joinID int64) ([]string, error) {
	if joinID == 0 {
		return nil, nil
	}
	other, err := s.store.AppByID(joinID)
	if err != nil || other.ProjectID != proj.ID {
		return nil, fmt.Errorf("app %d is not in this project", joinID)
	}
	if other.ComposePath == "" {
		return nil, fmt.Errorf("%s has no containers — only a container app has a network to join", other.Name)
	}
	name := proj.Slug + "_" + other.Slug + "_internal"
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	if _, err := runtime.Exec(ctx, runtime.Engine(app.Runtime), "network", "inspect", name); err != nil {
		return nil, fmt.Errorf("%s has no network %s — start it first", other.Name, name)
	}
	return []string{name}, nil
}

// recreateBinary brings a container binary up on freshly swapped files. A
// recreate rather than a restart: app/ was replaced by a rename, and the
// container's bind mount would otherwise keep pointing at the old directory.
func (s *Service) recreateBinary(app store.App) error {
	_, engine, workdir, pname, file, err := s.composeCtx(app.ID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	if _, err := runtime.Compose(ctx, engine, workdir, pname, file, "up", "-d", "--force-recreate"); err != nil {
		s.store.SetAppStatus(app.ID, store.AppError)
		return err // carries compose's output
	}
	return s.store.SetAppStatus(app.ID, store.AppRunning)
}
