// Package app wires the Flowsk application composition root, connecting pure
// domain services, the Cloudflare Code Mode JavaScript engine (`goja`), embedded
// Goose SQLite/PostgreSQL persistence, client-only local path bindings,
// ConnectRPC server/client adapters, and MCP servers behind `cli.Dependencies`.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/postgres"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/dockerctl"
	"github.com/mindmain/flowsk/internal/adapter/localpath"
	"github.com/mindmain/flowsk/internal/adapter/registry"
	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/transport/mcp"
)

var flowskUUIDNamespace = uuid.MustParse("6ba7b810-9dad-11d1-80b4-00c04fd430c8")

// deterministicUUID derives a stable UUIDv5 within Flowsk's internal namespace.
func deterministicUUID(parts ...string) uuid.UUID {
	return uuid.NewSHA1(flowskUUIDNamespace, []byte("flowsk:"+strings.Join(parts, ":")))
}

// sanitizeActorHandle normalizes an arbitrary username or handle into a valid
// Flowsk actor handle (`^[a-z0-9_]+(-[a-z0-9_]+)*$`, length 2..64).
func sanitizeActorHandle(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		if u, err := user.Current(); err == nil && strings.TrimSpace(u.Username) != "" {
			trimmed = strings.ToLower(strings.TrimSpace(u.Username))
		}
	}
	var b strings.Builder
	lastHyphen := false
	for _, r := range trimmed {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			lastHyphen = false
		case unicode.IsSpace(r) || r == '-' || r == '.' || r == '/' || r == '\\':
			if b.Len() > 0 && !lastHyphen {
				b.WriteByte('-')
				lastHyphen = true
			}
		}
		if b.Len() >= 60 {
			break
		}
	}
	res := strings.Trim(b.String(), "-")
	if len(res) < 2 {
		return "local-operator"
	}
	return res
}

// classifyActorKind maps CLI kind strings ("human", "agent", "ci") to domain ActorKind.
func classifyActorKind(rawKind, handle string) authctx.ActorKind {
	switch strings.ToLower(strings.TrimSpace(rawKind)) {
	case "agent", "ci":
		return authctx.ActorKindAgent
	case "human":
		return authctx.ActorKindHuman
	default:
		lower := strings.ToLower(handle)
		if strings.Contains(lower, "agent") || strings.Contains(lower, "claude") ||
			strings.Contains(lower, "gemini") || strings.Contains(lower, "codex") ||
			strings.Contains(lower, "bot") {
			return authctx.ActorKindAgent
		}
		return authctx.ActorKindHuman
	}
}

// Runtime manages lazy-initialized embedded SQLite engines, client-local path
// registries, and remote ConnectRPC clients across a CLI or server invocation.
type Runtime struct {
	mu      sync.Mutex
	engines map[string]*localEngine
}

// NewRuntime constructs a ready-to-execute Flowsk application Runtime.
func NewRuntime() *Runtime {
	return &Runtime{
		engines: make(map[string]*localEngine),
	}
}

// Close closes all opened embedded SQLite/PostgreSQL database adapters cleanly.
func (r *Runtime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var errsOut []error
	for path, eng := range r.engines {
		if err := eng.adapter.Close(); err != nil {
			errsOut = append(errsOut, fmt.Errorf("close engine %q: %w", path, err))
		}
		delete(r.engines, path)
	}
	return errors.Join(errsOut...)
}

// CLIDependencies returns the segregated `cli.Dependencies` backed by this Runtime.
func (r *Runtime) CLIDependencies() cli.Dependencies {
	return &runtimeDeps{rt: r}
}

func (r *Runtime) optionsFromCtx(ctx context.Context) cli.GlobalOptions {
	if opts, ok := cli.GlobalOptionsFromContext(ctx); ok {
		return opts
	}
	defaultDB, _ := cli.DefaultLocalDBFile()
	return cli.GlobalOptions{
		DBPath:    defaultDB,
		Workspace: "default",
		Format:    cli.FormatAuto,
	}
}

func normalizeSQLiteEngineKey(dbPath string) (string, error) {
	resolvedPath := strings.TrimSpace(dbPath)
	if resolvedPath == "" {
		var err error
		resolvedPath, err = cli.DefaultLocalDBFile()
		if err != nil {
			return "", err
		}
	}
	if resolvedPath != ":memory:" && !strings.HasPrefix(resolvedPath, "file::memory:") {
		abs, err := filepath.Abs(resolvedPath)
		if err == nil {
			resolvedPath = filepath.Clean(abs)
		}
	}
	return resolvedPath, nil
}

func (r *Runtime) openOrGetLocalEngine(ctx context.Context, dbPath string) (*localEngine, error) {
	resolvedPath, err := normalizeSQLiteEngineKey(dbPath)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, ok := r.engines[resolvedPath]; ok {
		return existing, nil
	}

	eng, err := newSQLiteEngineWithEvict(ctx, resolvedPath, true, func() error {
		return r.closeEngineForDB(context.Background(), resolvedPath)
	})
	if err != nil {
		return nil, err
	}
	r.engines[resolvedPath] = eng
	return eng, nil
}

// closeEngineForDB closes and evicts any cached embedded SQLite engine pointing
// at dbPath so snapshot restores replace the database cleanly without stale handles.
func (r *Runtime) closeEngineForDB(_ context.Context, dbPath string) error {
	resolvedPath, err := normalizeSQLiteEngineKey(dbPath)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	eng, ok := r.engines[resolvedPath]
	if !ok {
		return nil
	}
	delete(r.engines, resolvedPath)
	if eng != nil && eng.adapter != nil {
		return eng.adapter.Close()
	}
	return nil
}

type runtimeDeps struct {
	rt *Runtime
}

func (d *runtimeDeps) ServerRunner() cli.ServerRunner           { return &appServerRunner{rt: d.rt} }
func (d *runtimeDeps) MCPRunner() cli.MCPRunner                 { return &appMCPRunner{rt: d.rt} }
func (d *runtimeDeps) WorkspaceClient() cli.WorkspaceClient     { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) ProjectClient() cli.ProjectClient         { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) LocalPathRegistry() cli.LocalPathRegistry { return &localPathBridge{rt: d.rt} }
func (d *runtimeDeps) ObjectiveClient() cli.ObjectiveClient     { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) TaskClient() cli.TaskClient               { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) QuestionClient() cli.QuestionClient       { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) LanguageClient() cli.LanguageClient       { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) AuditClient() cli.AuditClient             { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) DatabaseAdmin() cli.DatabaseAdmin         { return &dbAdminBridge{} }
func (d *runtimeDeps) SnapshotAdmin() cli.SnapshotAdmin         { return &snapshotAdminBridge{rt: d.rt} }
func (d *runtimeDeps) DockerManager() cli.DockerManager         { return &dockerManagerBridge{rt: d.rt} }
func (d *runtimeDeps) SyncClient() cli.SyncClient               { return &syncBridge{rt: d.rt} }
func (d *runtimeDeps) IntegrationClient() cli.IntegrationClient { return &dualModeClient{rt: d.rt} }
func (d *runtimeDeps) WebhookClient() cli.WebhookClient         { return &webhookModeClient{rt: d.rt} }
func (d *runtimeDeps) OutputFormatter() cli.OutputFormatter     { return nil }

// localPathBridge adapts `internal/adapter/localpath.FileRegistry` to `cli.LocalPathRegistry`.
type localPathBridge struct {
	rt *Runtime
}

func (b *localPathBridge) openRegistry(ctx context.Context) (*localpath.FileRegistry, error) {
	opts := b.rt.optionsFromCtx(ctx)
	var regPath string
	if strings.TrimSpace(opts.ConfigFile) != "" {
		regPath = filepath.Join(filepath.Dir(filepath.Clean(opts.ConfigFile)), "local_paths.json")
	} else {
		var err error
		regPath, err = cli.DefaultLocalPathsFile()
		if err != nil {
			return nil, err
		}
	}
	return localpath.NewFileRegistry(regPath)
}

func (b *localPathBridge) Link(ctx context.Context, localDir, workspaceID, projectID string) (cli.LocalProjectBinding, error) {
	reg, err := b.openRegistry(ctx)
	if err != nil {
		return cli.LocalProjectBinding{}, err
	}
	wsSlug := strings.TrimSpace(workspaceID)
	if wsSlug == "" {
		wsSlug = "default"
	}
	projRef := strings.TrimSpace(projectID)
	projUUID, parseErr := uuid.Parse(projRef)
	if parseErr != nil {
		projUUID = deterministicUUID("localpath-proj", wsSlug, strings.ToLower(projRef))
	}
	bound, err := reg.LinkProject(ctx, localpath.LinkProjectInput{
		WorkspaceSlug: wsSlug,
		ProjectID:     projUUID,
		ProjectSlug:   projRef,
		LocalPath:     localDir,
	})
	if err != nil {
		return cli.LocalProjectBinding{}, err
	}
	return cli.LocalProjectBinding{
		LocalDir:     bound.LocalAbsPath,
		WorkspaceID:  bound.WorkspaceSlug,
		ProjectID:    bound.ProjectSlug,
		ProjectKey:   strings.ToUpper(bound.ProjectSlug),
		GitCommonDir: bound.GitCommonDir,
		GitRelPath:   bound.GitRelPath,
		LinkedAt:     bound.UpdatedAt,
	}, nil
}

func (b *localPathBridge) Unlink(ctx context.Context, localDir string) error {
	reg, err := b.openRegistry(ctx)
	if err != nil {
		return err
	}
	return reg.UnlinkProject(ctx, localDir)
}

func (b *localPathBridge) ResolveByDir(ctx context.Context, localDir string) (cli.LocalProjectBinding, error) {
	reg, err := b.openRegistry(ctx)
	if err != nil {
		return cli.LocalProjectBinding{}, err
	}
	bound, err := reg.ResolveByWorkingDir(ctx, localDir)
	if err != nil {
		return cli.LocalProjectBinding{}, err
	}
	return toCLILocalBinding(ctx, bound), nil
}

func (b *localPathBridge) ListByProject(ctx context.Context, workspaceID, projectID string) ([]cli.LocalProjectBinding, error) {
	reg, err := b.openRegistry(ctx)
	if err != nil {
		return nil, err
	}
	all, err := reg.ListBindings(ctx)
	if err != nil {
		return nil, err
	}
	wsFilter := strings.ToLower(strings.TrimSpace(workspaceID))
	projFilter := strings.ToLower(strings.TrimSpace(projectID))
	var out []cli.LocalProjectBinding
	for _, item := range all {
		if wsFilter != "" && strings.ToLower(item.WorkspaceSlug) != wsFilter {
			continue
		}
		if projFilter != "" &&
			strings.ToLower(item.ProjectSlug) != projFilter &&
			strings.ToLower(item.ProjectID.String()) != projFilter {
			continue
		}
		out = append(out, toCLILocalBinding(ctx, item))
	}
	return out, nil
}

func toCLILocalBinding(ctx context.Context, item localpath.LocalBinding) cli.LocalProjectBinding {
	commonDir := item.GitCommonDir
	relPath := item.GitRelPath
	if commonDir == "" && strings.TrimSpace(item.LocalAbsPath) != "" {
		gitMeta := localpath.InspectDirectoryGit(ctx, item.LocalAbsPath)
		commonDir = gitMeta.GitCommonDir
		if gitMeta.GitTopLevel != "" {
			if rel, err := filepath.Rel(gitMeta.GitTopLevel, item.LocalAbsPath); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				relPath = filepath.ToSlash(rel)
			}
		}
	}
	return cli.LocalProjectBinding{
		LocalDir:     item.LocalAbsPath,
		WorkspaceID:  item.WorkspaceSlug,
		ProjectID:    item.ProjectSlug,
		ProjectKey:   strings.ToUpper(item.ProjectSlug),
		GitCommonDir: commonDir,
		GitRelPath:   relPath,
		LinkedAt:     item.UpdatedAt,
	}
}

// dbAdminBridge implements `cli.DatabaseAdmin` across SQLite and PostgreSQL.
type dbAdminBridge struct{}

func openAdminAdapter(driver, dsn string) (db.DatabaseAdapter, error) {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "sqlite", "":
		path := strings.TrimSpace(dsn)
		if path == "" {
			var err error
			path, err = cli.DefaultLocalDBFile()
			if err != nil {
				return nil, err
			}
		}
		return sqlite.NewAdapter(sqlite.Config{
			FilePath:    path,
			EnableWAL:   true,
			ForeignKeys: true,
			BusyTimeout: 5 * time.Second,
			Synchronous: sqlite.SynchronousNormal,
		})
	case "postgres":
		return postgres.NewAdapter(postgres.Config{
			DSN: strings.TrimSpace(dsn),
		})
	default:
		return nil, errs.Validation("app.openAdminAdapter", fmt.Sprintf("unsupported db driver %q", driver))
	}
}

type upToMigrationRunner interface {
	UpTo(ctx context.Context, version int64) (int64, error)
}

func migrateAdapterUpTo(ctx context.Context, runner any, targetVersion int64) (int64, error) {
	if upTo, ok := runner.(upToMigrationRunner); ok {
		return upTo.UpTo(ctx, targetVersion)
	}
	mr, ok := runner.(db.MigrationRunner)
	if !ok {
		return 0, errs.Validation("app.MigrateUp", "migration runner unavailable")
	}
	statuses, err := mr.Status(ctx)
	if err != nil {
		return 0, err
	}
	if len(statuses) > 0 && targetVersion < statuses[0].Version {
		return 0, errs.Validation("app.MigrateUp", fmt.Sprintf("target migration version %d precedes earliest migration %d", targetVersion, statuses[0].Version))
	}
	ver, err := mr.Up(ctx)
	if err != nil {
		return 0, err
	}
	for ver > targetVersion {
		nextVer, downErr := mr.Down(ctx)
		if downErr != nil {
			return ver, downErr
		}
		if nextVer == ver {
			break
		}
		ver = nextVer
	}
	return ver, nil
}

func (dbAdminBridge) MigrateUp(ctx context.Context, in cli.MigrateUpInput) (cli.MigrationResult, error) {
	adapter, err := openAdminAdapter(in.Driver, in.DSN)
	if err != nil {
		return cli.MigrationResult{}, err
	}
	defer func() { _ = adapter.Close() }()

	before, _ := adapter.Migrations().Status(ctx)
	appliedBefore := countApplied(before)
	var ver int64
	if in.TargetVersion > 0 {
		ver, err = migrateAdapterUpTo(ctx, adapter.Migrations(), in.TargetVersion)
	} else {
		ver, err = adapter.Migrations().Up(ctx)
	}
	if err != nil {
		return cli.MigrationResult{}, err
	}
	after, _ := adapter.Migrations().Status(ctx)
	return cli.MigrationResult{
		Driver:         string(adapter.Dialect()),
		Direction:      "up",
		CurrentVersion: ver,
		AppliedCount:   max(0, countApplied(after)-appliedBefore),
	}, nil
}

func (dbAdminBridge) MigrateDown(ctx context.Context, in cli.MigrateDownInput) (cli.MigrationResult, error) {
	adapter, err := openAdminAdapter(in.Driver, in.DSN)
	if err != nil {
		return cli.MigrationResult{}, err
	}
	defer func() { _ = adapter.Close() }()

	steps := in.Steps
	if steps <= 0 {
		steps = 1
	}
	var ver int64
	applied := 0
	for i := 0; i < steps; i++ {
		v, stepErr := adapter.Migrations().Down(ctx)
		if stepErr != nil {
			return cli.MigrationResult{}, stepErr
		}
		ver = v
		applied++
	}
	return cli.MigrationResult{
		Driver:         string(adapter.Dialect()),
		Direction:      "down",
		CurrentVersion: ver,
		AppliedCount:   applied,
	}, nil
}

func (dbAdminBridge) MigrateStatus(ctx context.Context, driver, dsn string) ([]cli.MigrationStatusEntry, error) {
	adapter, err := openAdminAdapter(driver, dsn)
	if err != nil {
		return nil, err
	}
	defer func() { _ = adapter.Close() }()

	statuses, err := adapter.Migrations().Status(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cli.MigrationStatusEntry, 0, len(statuses))
	for _, st := range statuses {
		var appliedAt *time.Time
		if st.IsApplied && !st.AppliedAt.IsZero() {
			ts := st.AppliedAt
			appliedAt = &ts
		}
		out = append(out, cli.MigrationStatusEntry{
			Version:   st.Version,
			Name:      st.Name,
			Applied:   st.IsApplied,
			AppliedAt: appliedAt,
		})
	}
	return out, nil
}

func (dbAdminBridge) PingDB(ctx context.Context, driver, dsn string) error {
	adapter, err := openAdminAdapter(driver, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = adapter.Close() }()
	return adapter.Ping(ctx)
}

// snapshotAdminBridge implements `cli.SnapshotAdmin` using `volume.SharedVolumeAdapter`
// and Runtime engine eviction before atomic SQLite database replacement.
type snapshotAdminBridge struct {
	rt *Runtime
}

func (b *snapshotAdminBridge) openVolume(op, driver, dsn, volumeDir string) (*volume.Adapter, string, error) {
	normDriver := strings.ToLower(strings.TrimSpace(driver))
	if normDriver != "" && normDriver != "sqlite" {
		return nil, "", errs.Validation(op, "snapshots require --db-driver sqlite")
	}
	dbPath := strings.TrimSpace(dsn)
	if dbPath == "" {
		var err error
		dbPath, err = cli.DefaultLocalDBFile()
		if err != nil {
			return nil, "", err
		}
	}
	volDir := strings.TrimSpace(volumeDir)
	if volDir == "" {
		var err error
		volDir, err = cli.DefaultDataDir()
		if err != nil {
			return nil, "", err
		}
	}
	vol, err := volume.NewSharedVolumeAdapterWithDB(volDir, dbPath)
	if err != nil {
		return nil, "", err
	}
	return vol, dbPath, nil
}

func (b *snapshotAdminBridge) CreateSnapshot(ctx context.Context, in cli.CreateSnapshotInput) (cli.SnapshotView, error) {
	vol, _, err := b.openVolume("app.SnapshotAdmin.CreateSnapshot", in.Driver, in.DSN, in.VolumeDir)
	if err != nil {
		return cli.SnapshotView{}, err
	}
	if _, err := vol.EnsureLayout(ctx); err != nil {
		return cli.SnapshotView{}, err
	}
	meta, err := vol.Snapshots().CreateSnapshot(ctx, in.Label)
	if err != nil {
		return cli.SnapshotView{}, err
	}
	return toSnapshotView(meta), nil
}

func (b *snapshotAdminBridge) ListSnapshots(ctx context.Context, in cli.ListSnapshotsInput) (cli.SnapshotListResult, error) {
	vol, _, err := b.openVolume("app.SnapshotAdmin.ListSnapshots", in.Driver, in.DSN, in.VolumeDir)
	if err != nil {
		return cli.SnapshotListResult{}, err
	}
	items, err := vol.Snapshots().ListSnapshots(ctx)
	if err != nil {
		return cli.SnapshotListResult{}, err
	}
	views := make([]cli.SnapshotView, 0, len(items))
	for _, item := range items {
		views = append(views, toSnapshotView(item))
	}
	return cli.SnapshotListResult{Items: views}, nil
}

func (b *snapshotAdminBridge) VerifySnapshot(ctx context.Context, in cli.VerifySnapshotInput) (cli.SnapshotVerifyView, error) {
	vol, _, err := b.openVolume("app.SnapshotAdmin.VerifySnapshot", in.Driver, in.DSN, in.VolumeDir)
	if err != nil {
		return cli.SnapshotVerifyView{}, err
	}
	ver, err := vol.Snapshots().VerifySnapshot(ctx, in.SnapshotID)
	if err != nil {
		return cli.SnapshotVerifyView{}, err
	}
	return cli.SnapshotVerifyView{
		ID:             ver.ID,
		Filename:       filepath.Base(ver.FilePath),
		FilePath:       ver.FilePath,
		SizeBytes:      ver.SizeBytes,
		ExpectedSHA256: ver.ExpectedSHA256,
		ActualSHA256:   ver.ActualSHA256,
		ChecksumMatch:  ver.ChecksumMatch,
		IntegrityOK:    ver.IntegrityOK,
		Valid:          ver.Valid,
		CheckedAt:      ver.CheckedAt,
	}, nil
}

func (b *snapshotAdminBridge) RestoreSnapshot(ctx context.Context, in cli.RestoreSnapshotInput) (cli.SnapshotRestoreView, error) {
	vol, dbPath, err := b.openVolume("app.SnapshotAdmin.RestoreSnapshot", in.Driver, in.DSN, in.VolumeDir)
	if err != nil {
		return cli.SnapshotRestoreView{}, err
	}
	if _, err := vol.EnsureLayout(ctx); err != nil {
		return cli.SnapshotRestoreView{}, err
	}
	if b.rt != nil {
		if err := b.rt.closeEngineForDB(ctx, dbPath); err != nil {
			return cli.SnapshotRestoreView{}, err
		}
	}
	res, err := vol.Snapshots().RestoreSnapshot(ctx, in.SnapshotID)
	if err != nil {
		return cli.SnapshotRestoreView{}, err
	}
	return cli.SnapshotRestoreView{
		RestoredID:         res.RestoredID,
		TargetPath:         res.TargetPath,
		PreRestoreBackupID: res.PreRestoreBackupID,
		SizeBytes:          res.SizeBytes,
		ChecksumSHA256:     res.ChecksumSHA256,
		RestoredAt:         res.RestoredAt,
	}, nil
}

func (b *snapshotAdminBridge) PruneSnapshots(ctx context.Context, in cli.PruneSnapshotsInput) (cli.SnapshotPruneView, error) {
	vol, _, err := b.openVolume("app.SnapshotAdmin.PruneSnapshots", in.Driver, in.DSN, in.VolumeDir)
	if err != nil {
		return cli.SnapshotPruneView{}, err
	}
	removed, err := vol.Snapshots().PruneSnapshots(ctx, in.KeepLatest)
	if err != nil {
		return cli.SnapshotPruneView{}, err
	}
	return cli.SnapshotPruneView{
		Kept:    in.KeepLatest,
		Removed: removed,
	}, nil
}

func toSnapshotView(m volume.SnapshotMetadata) cli.SnapshotView {
	return cli.SnapshotView{
		ID:             m.ID,
		Filename:       filepath.Base(m.FilePath),
		FilePath:       m.FilePath,
		SizeBytes:      m.SizeBytes,
		ChecksumSHA256: m.ChecksumSHA256,
		CreatedAt:      m.CreatedAt,
	}
}

func countApplied(items []db.MigrationVersionStatus) int {
	n := 0
	for _, it := range items {
		if it.IsApplied {
			n++
		}
	}
	return n
}

// dockerManagerBridge implements `cli.DockerManager` using `internal/adapter/dockerctl`.
type dockerManagerBridge struct {
	rt *Runtime
}

func (b *dockerManagerBridge) newManager(ctx context.Context) *dockerctl.Manager {
	opts := b.rt.optionsFromCtx(ctx)
	flowskHome := ""
	if strings.TrimSpace(opts.ConfigFile) != "" {
		flowskHome = filepath.Dir(filepath.Clean(opts.ConfigFile))
	} else if dir, err := cli.DefaultFlowskHomeDir(); err == nil {
		flowskHome = dir
	}
	return dockerctl.NewManager(dockerctl.Config{
		FlowskHome: flowskHome,
	})
}

func (b *dockerManagerBridge) ListImages(ctx context.Context, imageRef string, includePrereleases bool) (cli.DockerImageListView, error) {
	resolvedImage := strings.Trim(strings.TrimSpace(imageRef), "/")
	if resolvedImage == "" {
		resolvedImage = registry.DefaultGHCRImage
	}

	tags, err := b.newManager(ctx).ListImages(ctx, resolvedImage, includePrereleases)
	if err != nil {
		if errors.Is(err, registry.ErrUnpublished) {
			return cli.DockerImageListView{
				Image:              resolvedImage,
				IncludePrereleases: includePrereleases,
				Status:             "unpublished",
				Message:            fmt.Sprintf("No public images published at %s yet (pass --local-image to 'flowsk docker install' for local builds).", resolvedImage),
				Items:              []cli.DockerImageTagView{},
			}, nil
		}
		return cli.DockerImageListView{}, err
	}

	views := make([]cli.DockerImageTagView, 0, len(tags))
	for _, t := range tags {
		views = append(views, cli.DockerImageTagView{
			Image:        resolvedImage,
			Tag:          t.Tag,
			Available:    t.Available,
			IsSemver:     t.IsSemver,
			IsPrerelease: t.IsPrerelease,
		})
	}
	return cli.DockerImageListView{
		Image:              resolvedImage,
		IncludePrereleases: includePrereleases,
		Status:             "ok",
		Items:              views,
	}, nil
}

func (b *dockerManagerBridge) Install(ctx context.Context, in cli.DockerInstallInput) (cli.DockerInstallView, error) {
	res, err := b.newManager(ctx).Install(ctx, dockerctl.InstallOptions{
		Profile:          in.Profile,
		Image:            in.Image,
		Tag:              in.Tag,
		Port:             in.Port,
		BindHost:         in.BindHost,
		DBDriver:         in.DBDriver,
		EnableAuth:       in.EnableAuth,
		AuthToken:        in.AuthToken,
		DisableUI:        in.DisableUI,
		LocalImage:       in.LocalImage,
		DryRun:           in.DryRun,
		ComposeDir:       in.ComposeDir,
		DefaultWorkspace: in.DefaultWorkspace,
	})
	if err != nil {
		return cli.DockerInstallView{}, err
	}
	return cli.DockerInstallView{
		Profile:       res.Profile,
		Image:         res.Image,
		Tag:           res.Tag,
		ContainerName: res.ContainerName,
		StackPrefix:   res.StackPrefix,
		ComposeDir:    res.ComposeDir,
		Port:          res.Port,
		BindHost:      res.BindHost,
		DBDriver:      res.DBDriver,
		ServerURL:     res.ServerURL,
		AuthToken:     res.AuthToken,
		HasAuth:       res.HasAuth,
		InstanceID:    res.InstanceID,
		UIEnabled:     res.UIEnabled,
		LocalImage:    res.LocalImage,
		DryRun:        res.DryRun,
	}, nil
}

func (b *dockerManagerBridge) Status(ctx context.Context, in cli.DockerStatusInput) (cli.DockerStatusItemView, error) {
	st, err := b.newManager(ctx).Status(ctx, in.Profile, in.ComposeDir, in.ServerURL, in.AuthToken)
	if err != nil {
		return cli.DockerStatusItemView{}, err
	}
	return cli.DockerStatusItemView{
		Profile:       st.Profile,
		Active:        in.Active,
		Image:         st.Image,
		Tag:           st.Tag,
		ContainerName: st.ContainerName,
		StackPrefix:   st.StackPrefix,
		ComposeDir:    st.ComposeDir,
		Port:          st.Port,
		DBDriver:      st.DBDriver,
		State:         st.State,
		Health:        st.Health,
		Running:       st.Running,
		HealthzOK:     st.HealthzOK,
		ServerURL:     st.ServerURL,
		InstanceID:    st.InstanceID,
		ServerVersion: st.ServerVersion,
	}, nil
}

func (b *dockerManagerBridge) Start(ctx context.Context, composeDir string) error {
	return b.newManager(ctx).Start(ctx, composeDir)
}

func (b *dockerManagerBridge) Stop(ctx context.Context, composeDir string) error {
	return b.newManager(ctx).Stop(ctx, composeDir)
}

func (b *dockerManagerBridge) Remove(ctx context.Context, composeDir string, purgeVolumes bool) error {
	_, err := b.newManager(ctx).Remove(ctx, composeDir, purgeVolumes)
	return err
}

func (b *dockerManagerBridge) Upgrade(ctx context.Context, in cli.DockerUpgradeInput) (cli.DockerUpgradeView, error) {
	res, err := b.newManager(ctx).Upgrade(ctx, dockerctl.UpgradeOptions{
		Profile:                in.Profile,
		ComposeDir:             in.ComposeDir,
		Image:                  in.Image,
		NewTag:                 in.NewTag,
		DBDriver:               in.DBDriver,
		Port:                   in.Port,
		AuthToken:              in.AuthToken,
		TakePreUpgradeSnapshot: in.TakePreUpgradeSnapshot,
		Force:                  in.Force,
		LocalImage:             in.LocalImage,
		DryRun:                 in.DryRun,
	})
	if err != nil {
		return cli.DockerUpgradeView{}, err
	}
	return cli.DockerUpgradeView{
		Profile:       res.Profile,
		ComposeDir:    res.ComposeDir,
		Image:         res.Image,
		PreviousTag:   res.PreviousTag,
		NewTag:        res.NewTag,
		DBDriver:      res.DBDriver,
		SnapshotID:    res.SnapshotID,
		InstanceID:    res.InstanceID,
		ServerURL:     res.ServerURL,
		AlreadyLatest: res.AlreadyLatest,
		DryRun:        res.DryRun,
	}, nil
}

// dualModeClient routes every CLI client call either to the in-process local
// SQLite engine (when ServerURL is empty) or over HTTP/ConnectRPC to a remote
// `flowsk serve` node (when ServerURL is configured).
type dualModeClient struct {
	rt *Runtime
}

// ensure unused import guard for mcp in runtime.go.
var _ = mcp.TransportStdio
var _ = os.ErrNotExist
