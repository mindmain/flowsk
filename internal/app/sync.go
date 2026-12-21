// File sync.go implements `cli.SyncClient` (`syncBridge`), endpoint resolution
// across `~/.flowsk/config.yaml` profiles, HTTP(S) ConnectRPC servers, and local
// SQLite database files, automatic pre-sync SQLite backup snapshots, and
// bidirectional domain/Protobuf snapshot conversion for peer-to-peer mirroring.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_sync_pb "github.com/mindmain/flowsk/gen/go/flowsk/sync/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/client"
	"github.com/mindmain/flowsk/internal/adapter/db/postgres"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/domain/errs"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/version"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type mdSyncBridge struct {
	store *mdstore.FileStore
}

func (b mdSyncBridge) ListAllWorkspaceDocs(
	ctx context.Context,
	workspaceFilter *uuid.UUID,
) ([]domainsync.DocRecord, []domainsync.DocRecord, error) {
	pDocs, tDocs, err := b.store.ListAllWorkspaceDocs(ctx, workspaceFilter)
	if err != nil {
		return nil, nil, err
	}
	outP := make([]domainsync.DocRecord, len(pDocs))
	for i, d := range pDocs {
		outP[i] = domainsync.DocRecord{
			Kind:        domainsync.DocKindProject,
			WorkspaceID: d.WorkspaceID,
			EntityID:    d.EntityID,
			Content:     d.Content,
			SHA256:      d.SHA256,
		}
	}
	outT := make([]domainsync.DocRecord, len(tDocs))
	for i, d := range tDocs {
		outT[i] = domainsync.DocRecord{
			Kind:        domainsync.DocKindTask,
			WorkspaceID: d.WorkspaceID,
			EntityID:    d.EntityID,
			Content:     d.Content,
			SHA256:      d.SHA256,
		}
	}
	return outP, outT, nil
}

func (b mdSyncBridge) MirrorWorkspaceDocs(
	ctx context.Context,
	fullMirror bool,
	scopeWorkspaceIDs []uuid.UUID,
	projectDocs []domainsync.DocRecord,
	taskDocs []domainsync.DocRecord,
) error {
	toMD := func(in []domainsync.DocRecord) []mdstore.DocRecord {
		out := make([]mdstore.DocRecord, len(in))
		for i, d := range in {
			out[i] = mdstore.DocRecord{
				WorkspaceID: d.WorkspaceID,
				EntityID:    d.EntityID,
				Content:     d.Content,
				SHA256:      d.SHA256,
			}
		}
		return out
	}
	return b.store.MirrorWorkspaceDocs(ctx, fullMirror, scopeWorkspaceIDs, toMD(projectDocs), toMD(taskDocs))
}

// newSyncServiceFromEngine constructs a `domainsync.Service` bound to eng's
// concrete SQLite/PostgreSQL adapter and optional mdstore FileStore.
func newSyncServiceFromEngine(eng *localEngine) domainsync.Service {
	if eng == nil || eng.adapter == nil {
		return nil
	}
	var repo domainsync.Repository
	switch a := eng.adapter.(type) {
	case *sqlite.Adapter:
		repo = sqlite.NewSyncRepository(a)
	case *postgres.Adapter:
		repo = postgres.NewSyncRepository(a)
	default:
		return nil
	}
	var md domainsync.MarkdownSyncStore
	if eng.mdStore != nil {
		md = mdSyncBridge{store: eng.mdStore}
	}
	return domainsync.NewService(repo, eng.adapter.TxManager(), md, version.NormalizedTag())
}

func (r *Runtime) cachedEngineForDB(dbPath string) (*localEngine, bool) {
	if r == nil {
		return nil, false
	}
	resolvedPath, err := normalizeSQLiteEngineKey(dbPath)
	if err != nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	eng, ok := r.engines[resolvedPath]
	return eng, ok && eng != nil && eng.adapter != nil
}

type syncEndpoint struct {
	kind      string
	label     string
	baseURL   string
	authToken string
	dbPath    string
	exists    bool
}

func (e syncEndpoint) isRemote() bool {
	return e.kind == string(config.ProfileKindRemote) || e.kind == string(config.ProfileKindDocker)
}

// syncBridge implements `cli.SyncClient` across local SQLite files, named
// `~/.flowsk/config.yaml` profiles, and remote ConnectRPC Flowsk servers.
type syncBridge struct {
	rt *Runtime
}

var _ cli.SyncClient = (*syncBridge)(nil)

func (b *syncBridge) GetInstanceInfo(
	ctx context.Context,
	target cli.SyncEndpointRef,
	workspaceSlug string,
) (cli.SyncInstanceInfoView, error) {
	const op = "app.Sync.GetInstanceInfo"
	if err := checkSyncCtx(ctx, op); err != nil {
		return cli.SyncInstanceInfoView{}, err
	}
	ep, err := b.resolveEndpoint(ctx, op, target, false, false)
	if err != nil {
		return cli.SyncInstanceInfoView{}, err
	}
	return b.fetchEndpointInfo(ctx, ep, strings.TrimSpace(workspaceSlug))
}

func (b *syncBridge) Status(ctx context.Context, in cli.SyncStatusInput) (cli.SyncStatusView, error) {
	const op = "app.Sync.Status"
	if err := checkSyncCtx(ctx, op); err != nil {
		return cli.SyncStatusView{}, err
	}
	if strings.TrimSpace(in.From.Ref) == "" {
		return cli.SyncStatusView{}, errs.Validation(op, "--from endpoint is required", errs.FieldViolation{
			Field:       "from",
			Description: "from endpoint reference must not be empty",
		})
	}
	wsSlug := strings.TrimSpace(in.WorkspaceSlug)

	fromEp, err := b.resolveEndpoint(ctx, op, in.From, false, false)
	if err != nil {
		return cli.SyncStatusView{}, err
	}
	toEp, err := b.resolveEndpoint(ctx, op, in.To, false, false)
	if err != nil {
		return cli.SyncStatusView{}, err
	}

	srcFP, err := b.fetchEndpointFingerprint(ctx, fromEp, wsSlug)
	if err != nil {
		return cli.SyncStatusView{}, fmt.Errorf("inspect source %q: %w", fromEp.label, err)
	}

	dstFP, err := b.fetchEndpointFingerprintAllowMissingWorkspace(ctx, toEp, wsSlug)
	if err != nil {
		return cli.SyncStatusView{}, fmt.Errorf("inspect target %q: %w", toEp.label, err)
	}

	identical := strings.EqualFold(srcFP.FingerprintSHA256, dstFP.FingerprintSHA256) && srcFP.FingerprintSHA256 != ""
	status := "DRIFTED"
	if identical {
		status = "IDENTICAL"
	}

	return cli.SyncStatusView{
		Status:                  status,
		Identical:               identical,
		SelfSync:                srcFP.InstanceID != uuid.Nil && srcFP.InstanceID == dstFP.InstanceID,
		WorkspaceSlug:           wsSlug,
		SourceEndpoint:          fromEp.label,
		SourceKind:              fromEp.kind,
		SourceInstanceID:        srcFP.InstanceID.String(),
		SourceFingerprintSHA256: srcFP.FingerprintSHA256,
		SourceCounts:            domainCountsToCLI(srcFP.Counts),
		TargetEndpoint:          toEp.label,
		TargetKind:              toEp.kind,
		TargetInstanceID:        dstFP.InstanceID.String(),
		TargetFingerprintSHA256: dstFP.FingerprintSHA256,
		TargetCounts:            domainCountsToCLI(dstFP.Counts),
		CheckedAt:               time.Now().UTC(),
	}, nil
}

func (b *syncBridge) Diff(ctx context.Context, in cli.SyncDiffInput) (cli.SyncDiffView, error) {
	const op = "app.Sync.Diff"
	if err := checkSyncCtx(ctx, op); err != nil {
		return cli.SyncDiffView{}, err
	}
	if strings.TrimSpace(in.From.Ref) == "" {
		return cli.SyncDiffView{}, errs.Validation(op, "--from endpoint is required", errs.FieldViolation{
			Field:       "from",
			Description: "from endpoint reference must not be empty",
		})
	}
	wsSlug := strings.TrimSpace(in.WorkspaceSlug)

	fromEp, err := b.resolveEndpoint(ctx, op, in.From, false, false)
	if err != nil {
		return cli.SyncDiffView{}, err
	}
	toEp, err := b.resolveEndpoint(ctx, op, in.To, false, true)
	if err != nil {
		return cli.SyncDiffView{}, err
	}

	if err := b.rejectSelfSyncBeforeExport(ctx, op, fromEp, toEp); err != nil {
		return cli.SyncDiffView{}, err
	}

	domainSnap, pbSnap, err := b.exportEndpointSnapshot(ctx, fromEp, wsSlug)
	if err != nil {
		return cli.SyncDiffView{}, fmt.Errorf("export source %q: %w", fromEp.label, err)
	}

	res, err := b.importIntoEndpoint(ctx, toEp, domainSnap, pbSnap, wsSlug, true)
	if err != nil {
		return cli.SyncDiffView{}, fmt.Errorf("simulate diff against target %q: %w", toEp.label, err)
	}

	identical := !res.Diff.HasChanges() && strings.EqualFold(res.SourceFingerprintSHA256, res.TargetFingerprintBeforeSHA256)
	return cli.SyncDiffView{
		Identical:                     identical,
		WorkspaceSlug:                 wsSlug,
		SourceEndpoint:                fromEp.label,
		SourceKind:                    fromEp.kind,
		SourceInstanceID:              res.SourceInstanceID,
		SourceFingerprintSHA256:       res.SourceFingerprintSHA256,
		TargetEndpoint:                toEp.label,
		TargetKind:                    toEp.kind,
		TargetInstanceID:              res.TargetInstanceID,
		TargetFingerprintBeforeSHA256: res.TargetFingerprintBeforeSHA256,
		TargetFingerprintAfterSHA256:  res.TargetFingerprintAfterSHA256,
		Diff:                          res.Diff,
		CheckedAt:                     time.Now().UTC(),
	}, nil
}

func (b *syncBridge) Import(ctx context.Context, in cli.SyncImportInput) (cli.SyncImportView, error) {
	const op = "app.Sync.Import"
	if err := checkSyncCtx(ctx, op); err != nil {
		return cli.SyncImportView{}, err
	}
	if strings.TrimSpace(in.From.Ref) == "" {
		return cli.SyncImportView{}, errs.Validation(op, "--from endpoint is required", errs.FieldViolation{
			Field:       "from",
			Description: "from endpoint reference must not be empty",
		})
	}
	wsSlug := strings.TrimSpace(in.WorkspaceSlug)

	fromEp, err := b.resolveEndpoint(ctx, op, in.From, false, false)
	if err != nil {
		return cli.SyncImportView{}, err
	}
	toEp, err := b.resolveEndpoint(ctx, op, in.To, true, false)
	if err != nil {
		return cli.SyncImportView{}, err
	}

	if err := b.rejectSelfSyncBeforeExport(ctx, op, fromEp, toEp); err != nil {
		return cli.SyncImportView{}, err
	}

	var preSyncSnapshotID string
	if !in.DryRun && !toEp.isRemote() && toEp.exists {
		if b.rt != nil {
			if closeErr := b.rt.closeEngineForDB(ctx, toEp.dbPath); closeErr != nil {
				return cli.SyncImportView{}, fmt.Errorf("flush cached target engine before pre-sync snapshot: %w", closeErr)
			}
		}
		snapID, snapErr := createLocalPreSyncSnapshot(ctx, toEp.dbPath)
		if snapErr != nil {
			return cli.SyncImportView{}, snapErr
		}
		preSyncSnapshotID = snapID
	}

	domainSnap, pbSnap, err := b.exportEndpointSnapshot(ctx, fromEp, wsSlug)
	if err != nil {
		return cli.SyncImportView{}, fmt.Errorf("export source %q: %w", fromEp.label, err)
	}

	res, err := b.importIntoEndpoint(ctx, toEp, domainSnap, pbSnap, wsSlug, in.DryRun)
	if err != nil {
		return cli.SyncImportView{}, fmt.Errorf("import snapshot onto target %q: %w", toEp.label, err)
	}
	res.SourceEndpoint = fromEp.label
	res.SourceKind = fromEp.kind
	res.TargetEndpoint = toEp.label
	res.TargetKind = toEp.kind
	res.PreSyncSnapshotID = preSyncSnapshotID
	res.WorkspaceSlug = wsSlug

	if !in.DryRun && !toEp.isRemote() && b.rt != nil {
		_ = b.rt.closeEngineForDB(ctx, toEp.dbPath)
	}
	return res, nil
}

func (b *syncBridge) rejectSelfSyncBeforeExport(ctx context.Context, op string, fromEp, toEp syncEndpoint) error {
	srcInfo, err := b.fetchEndpointInfo(ctx, fromEp, "")
	if err != nil {
		return fmt.Errorf("inspect source %q: %w", fromEp.label, err)
	}
	if !toEp.isRemote() && !toEp.exists {
		// Target SQLite file does not exist yet on disk, so it will mint a fresh UUID distinct from source.
		return nil
	}
	dstInfo, err := b.fetchEndpointInfo(ctx, toEp, "")
	if err != nil {
		return fmt.Errorf("inspect target %q: %w", toEp.label, err)
	}
	if srcInfo.InstanceID != "" && srcInfo.InstanceID == dstInfo.InstanceID {
		return errs.Validation(op, fmt.Sprintf("cannot sync instance %s with itself (%s -> %s)", srcInfo.InstanceID, fromEp.label, toEp.label), errs.FieldViolation{
			Field:       "from",
			Description: "source and target share the same permanent instance_id",
		})
	}
	return nil
}

func (b *syncBridge) resolveEndpoint(
	ctx context.Context,
	op string,
	ref cli.SyncEndpointRef,
	allowCreateDB bool,
	allowMissingTargetFile bool,
) (syncEndpoint, error) {
	opts := b.rt.optionsFromCtx(ctx)
	cfgFile, err := resolveSyncConfigFile(opts)
	if err != nil {
		return syncEndpoint{}, err
	}

	rawRef := strings.TrimSpace(ref.Ref)
	tokenOverride := strings.TrimSpace(ref.AuthToken)

	// 1. Empty reference resolves to the currently active CLI target.
	if rawRef == "" {
		if opts.IsRemoteMode() {
			normURL, uErr := client.ValidateBaseURL(opts.ServerURL)
			if uErr != nil {
				return syncEndpoint{}, uErr
			}
			kind := string(config.ProfileKindRemote)
			label := normURL
			if profName := strings.TrimSpace(opts.Profile); profName != "" {
				if store, lErr := config.LoadProfileStore(cfgFile); lErr == nil {
					if prof, ok := store.Profiles[profName]; ok && (prof.Kind == config.ProfileKindDocker || prof.Docker != nil) {
						kind = string(config.ProfileKindDocker)
					}
				}
				label = fmt.Sprintf("%s (%s)", profName, normURL)
			}
			return syncEndpoint{
				kind:      kind,
				label:     label,
				baseURL:   normURL,
				authToken: firstNonEmpty(tokenOverride, opts.AuthToken),
				exists:    true,
			}, nil
		}

		dbPath := strings.TrimSpace(opts.DBPath)
		if dbPath == "" {
			dbPath, err = cli.DefaultLocalDBFile()
			if err != nil {
				return syncEndpoint{}, err
			}
		}
		return resolveLocalSyncEndpoint(op, dbPath, strings.TrimSpace(opts.Profile), allowCreateDB, allowMissingTargetFile)
	}

	// 2. Named profile from ~/.flowsk/config.yaml.
	store, loadErr := config.LoadProfileStore(cfgFile)
	if loadErr != nil {
		return syncEndpoint{}, fmt.Errorf("%s: load config profiles: %w", op, loadErr)
	}
	if prof, ok := store.Profiles[rawRef]; ok {
		kind := effectiveProfileKind(prof)
		if kind == config.ProfileKindDocker || kind == config.ProfileKindRemote {
			normURL, uErr := client.ValidateBaseURL(prof.ServerURL)
			if uErr != nil {
				return syncEndpoint{}, fmt.Errorf("%s: profile %q has invalid server-url: %w", op, rawRef, uErr)
			}
			return syncEndpoint{
				kind:      string(kind),
				label:     fmt.Sprintf("%s (%s)", rawRef, normURL),
				baseURL:   normURL,
				authToken: firstNonEmpty(tokenOverride, prof.AuthToken),
				exists:    true,
			}, nil
		}
		dbPath := strings.TrimSpace(prof.DBPath)
		if dbPath == "" {
			dbPath, err = cli.DefaultLocalDBFile()
			if err != nil {
				return syncEndpoint{}, err
			}
		}
		return resolveLocalSyncEndpoint(op, dbPath, rawRef, allowCreateDB, allowMissingTargetFile)
	}

	// 3. Explicit HTTP/HTTPS URL.
	lowerRef := strings.ToLower(rawRef)
	if strings.HasPrefix(lowerRef, "http://") || strings.HasPrefix(lowerRef, "https://") {
		normURL, uErr := client.ValidateBaseURL(rawRef)
		if uErr != nil {
			return syncEndpoint{}, uErr
		}
		return syncEndpoint{
			kind:      string(config.ProfileKindRemote),
			label:     normURL,
			baseURL:   normURL,
			authToken: tokenOverride,
			exists:    true,
		}, nil
	}
	if strings.Contains(rawRef, "://") {
		return syncEndpoint{}, errs.Validation(op, fmt.Sprintf("unsupported sync endpoint URL scheme in %q: must be http:// or https://", rawRef), errs.FieldViolation{
			Field:       "endpoint",
			Description: "only http:// and https:// URLs are supported",
		})
	}

	// 4. Explicit local SQLite database file path.
	if looksLikeLocalSQLitePath(rawRef) {
		return resolveLocalSyncEndpoint(op, rawRef, "", allowCreateDB, allowMissingTargetFile)
	}

	// 5. Reject unrecognized endpoint reference cleanly without silent fallback.
	return syncEndpoint{}, errs.Validation(op, fmt.Sprintf("unknown sync endpoint %q: not a registered profile in %s, http(s):// URL, or local SQLite .db path", rawRef, cfgFile), errs.FieldViolation{
		Field:       "endpoint",
		Description: "specify a valid profile name, HTTP(S) URL, or local SQLite .db file path",
	})
}

func resolveSyncConfigFile(opts cli.GlobalOptions) (string, error) {
	if strings.TrimSpace(opts.ConfigFile) != "" {
		return filepath.Clean(strings.TrimSpace(opts.ConfigFile)), nil
	}
	return cli.DefaultConfigFile()
}

func effectiveProfileKind(prof config.ProfileConfig) config.ProfileKind {
	if prof.Kind.Valid() {
		return prof.Kind
	}
	switch {
	case prof.Docker != nil:
		return config.ProfileKindDocker
	case strings.TrimSpace(prof.ServerURL) != "":
		return config.ProfileKindRemote
	default:
		return config.ProfileKindLocal
	}
}

func looksLikeLocalSQLitePath(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	lowerExt := strings.ToLower(filepath.Ext(trimmed))
	if lowerExt == ".db" || lowerExt == ".sqlite" || lowerExt == ".sqlite3" {
		return true
	}
	if strings.ContainsAny(trimmed, `/\`) {
		return true
	}
	info, err := os.Stat(trimmed)
	return err == nil && !info.IsDir()
}

func resolveLocalSyncEndpoint(
	op, rawPath, profileLabel string,
	allowCreateDB bool,
	allowMissingTargetFile bool,
) (syncEndpoint, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return syncEndpoint{}, errs.Validation(op, "local SQLite database path must not be empty")
	}
	if trimmed == ":memory:" || strings.HasPrefix(trimmed, "file::memory:") || strings.Contains(trimmed, "mode=memory") {
		return syncEndpoint{}, errs.Validation(op, "in-memory SQLite databases cannot be targeted as sync endpoints")
	}

	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return syncEndpoint{}, fmt.Errorf("%s: resolve database path %q: %w", op, trimmed, err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil {
		absPath = filepath.Clean(resolved)
	}

	info, statErr := os.Stat(absPath)
	exists := false
	switch {
	case statErr == nil:
		if info.IsDir() {
			return syncEndpoint{}, errs.Validation(op, fmt.Sprintf("sync SQLite path %q is a directory, expected a database file", absPath), errs.FieldViolation{
				Field:       "db_path",
				Description: "path must reference a file, not a directory",
			})
		}
		exists = true
	case errors.Is(statErr, os.ErrNotExist):
		if !allowCreateDB && !allowMissingTargetFile {
			return syncEndpoint{}, errs.New(errs.ErrNotFound, op, fmt.Sprintf("local SQLite database %q does not exist", absPath))
		}
	default:
		return syncEndpoint{}, fmt.Errorf("%s: inspect database %q: %w", op, absPath, statErr)
	}

	label := absPath
	if profileLabel != "" {
		label = fmt.Sprintf("%s (%s)", profileLabel, absPath)
	}
	return syncEndpoint{
		kind:   string(config.ProfileKindLocal),
		label:  label,
		dbPath: absPath,
		exists: exists,
	}, nil
}

func (b *syncBridge) openLocalSyncService(ctx context.Context, dbPath string, readOnly bool) (domainsync.Service, func(), error) {
	const op = "app.Sync.openLocalSyncService"
	if readOnly && b.rt != nil {
		if eng, ok := b.rt.cachedEngineForDB(dbPath); ok {
			if svc := newSyncServiceFromEngine(eng); svc != nil {
				return svc, func() {}, nil
			}
		}
	}

	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
			return nil, nil, fmt.Errorf("%s: create database directory: %w", op, err)
		}
	}

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:         dbPath,
		EnableWAL:        true,
		ForeignKeys:      true,
		BusyTimeout:      10 * time.Second,
		Synchronous:      sqlite.SynchronousNormal,
		MaxReadOpenConns: 4,
	})
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = adapter.Close()
	}

	needMigrate := !readOnly
	if readOnly {
		statuses, stErr := adapter.Migrations().Status(ctx)
		if stErr != nil {
			cleanup()
			return nil, nil, fmt.Errorf("%s: inspect migrations on %q: %w", op, dbPath, stErr)
		}
		for _, st := range statuses {
			if !st.IsApplied {
				needMigrate = true
				break
			}
		}
	}
	if needMigrate {
		if _, mErr := adapter.Migrations().Up(ctx); mErr != nil {
			cleanup()
			return nil, nil, fmt.Errorf("%s: apply migrations on %q: %w", op, dbPath, mErr)
		}
	}

	mdRoot := filepath.Dir(dbPath)
	var md domainsync.MarkdownSyncStore
	if !readOnly || dirExistsOnDisk(filepath.Join(mdRoot, mdstore.ProjectsSubdir)) || dirExistsOnDisk(filepath.Join(mdRoot, mdstore.TasksSubdir)) {
		fsStore, fsErr := mdstore.NewFileStore(mdRoot)
		if fsErr != nil {
			cleanup()
			return nil, nil, fsErr
		}
		md = mdSyncBridge{store: fsStore}
	}

	svc := domainsync.NewService(sqlite.NewSyncRepository(adapter), adapter.TxManager(), md, version.NormalizedTag())
	return svc, cleanup, nil
}

func openRemoteSyncClient(ep syncEndpoint) (flowsk_sync_pbconnect.SyncServiceClient, error) {
	prov, err := client.NewValidatedProvider(client.Config{
		BaseURL:   ep.baseURL,
		AuthToken: ep.authToken,
		Timeout:   60 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return prov.SyncClient(), nil
}

func (b *syncBridge) fetchEndpointInfo(ctx context.Context, ep syncEndpoint, workspaceSlug string) (cli.SyncInstanceInfoView, error) {
	if ep.isRemote() {
		cliClient, err := openRemoteSyncClient(ep)
		if err != nil {
			return cli.SyncInstanceInfoView{}, err
		}
		resp, err := cliClient.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{
			WorkspaceSlug: workspaceSlug,
		}))
		if err != nil {
			return cli.SyncInstanceInfoView{}, err
		}
		return protoInfoToCLI(ep, workspaceSlug, resp.Msg), nil
	}

	svc, cleanup, err := b.openLocalSyncService(ctx, ep.dbPath, true)
	if err != nil {
		return cli.SyncInstanceInfoView{}, err
	}
	defer cleanup()

	info, err := svc.GetInstanceInfo(ctx, workspaceSlug)
	if err != nil {
		return cli.SyncInstanceInfoView{}, err
	}
	var lastSyncedFrom string
	if info.LastSyncedFromInstanceID != nil && *info.LastSyncedFromInstanceID != uuid.Nil {
		lastSyncedFrom = info.LastSyncedFromInstanceID.String()
	}
	var lastSyncedAt *time.Time
	if info.LastSyncedAt != nil && !info.LastSyncedAt.IsZero() {
		ts := info.LastSyncedAt.UTC()
		lastSyncedAt = &ts
	}
	return cli.SyncInstanceInfoView{
		Endpoint:                 ep.label,
		Kind:                     ep.kind,
		InstanceID:               info.InstanceID.String(),
		LastSyncedFromInstanceID: lastSyncedFrom,
		LastSyncedAt:             lastSyncedAt,
		ServerVersion:            info.ServerVersion,
		WorkspaceSlug:            workspaceSlug,
		Counts:                   domainCountsToCLI(info.Counts),
	}, nil
}

func (b *syncBridge) fetchEndpointFingerprint(ctx context.Context, ep syncEndpoint, workspaceSlug string) (domainsync.SyncFingerprint, error) {
	if ep.isRemote() {
		cliClient, err := openRemoteSyncClient(ep)
		if err != nil {
			return domainsync.SyncFingerprint{}, err
		}
		resp, err := cliClient.GetSyncFingerprint(ctx, connect.NewRequest(&flowsk_sync_pb.GetSyncFingerprintRequest{
			WorkspaceSlug: workspaceSlug,
		}))
		if err != nil {
			return domainsync.SyncFingerprint{}, err
		}
		return protoFingerprintToDomain(resp.Msg)
	}

	svc, cleanup, err := b.openLocalSyncService(ctx, ep.dbPath, true)
	if err != nil {
		return domainsync.SyncFingerprint{}, err
	}
	defer cleanup()

	return svc.GetSyncFingerprint(ctx, workspaceSlug)
}

func (b *syncBridge) fetchEndpointFingerprintAllowMissingWorkspace(
	ctx context.Context,
	ep syncEndpoint,
	workspaceSlug string,
) (domainsync.SyncFingerprint, error) {
	fp, err := b.fetchEndpointFingerprint(ctx, ep, workspaceSlug)
	if err == nil || workspaceSlug == "" {
		return fp, err
	}
	if !isSyncNotFoundError(err) {
		return domainsync.SyncFingerprint{}, err
	}
	info, infoErr := b.fetchEndpointInfo(ctx, ep, "")
	if infoErr != nil {
		return domainsync.SyncFingerprint{}, err
	}
	instID, parseErr := uuid.Parse(strings.TrimSpace(info.InstanceID))
	if parseErr != nil {
		return domainsync.SyncFingerprint{}, err
	}
	emptyNorm := domainsync.NormalizeSnapshot(domainsync.InstanceSnapshot{
		InstanceID:    instID,
		WorkspaceSlug: workspaceSlug,
	})
	return domainsync.SyncFingerprint{
		InstanceID:        instID,
		WorkspaceSlug:     workspaceSlug,
		FingerprintSHA256: emptyNorm.FingerprintSHA256,
		GeneratedAt:       time.Now().UTC(),
	}, nil
}

func isSyncNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errs.ErrNotFound) {
		return true
	}
	return connect.CodeOf(err) == connect.CodeNotFound
}

func (b *syncBridge) exportEndpointSnapshot(
	ctx context.Context,
	ep syncEndpoint,
	workspaceSlug string,
) (domainsync.InstanceSnapshot, *flowsk_sync_pb.InstanceSnapshot, error) {
	if ep.isRemote() {
		cliClient, err := openRemoteSyncClient(ep)
		if err != nil {
			return domainsync.InstanceSnapshot{}, nil, err
		}
		resp, err := cliClient.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{
			WorkspaceSlug: workspaceSlug,
		}))
		if err != nil {
			return domainsync.InstanceSnapshot{}, nil, err
		}
		pbSnap := resp.Msg.GetSnapshot()
		if pbSnap == nil {
			return domainsync.InstanceSnapshot{}, nil, errs.New(errs.ErrPreconditionFailed, "app.Sync.exportEndpointSnapshot", "remote server returned empty snapshot")
		}
		domainSnap, convErr := protoSnapshotToDomain("app.Sync.exportEndpointSnapshot", pbSnap)
		if convErr != nil {
			return domainsync.InstanceSnapshot{}, nil, convErr
		}
		return domainSnap, pbSnap, nil
	}

	svc, cleanup, err := b.openLocalSyncService(ctx, ep.dbPath, true)
	if err != nil {
		return domainsync.InstanceSnapshot{}, nil, err
	}
	defer cleanup()

	domainSnap, err := svc.ExportSnapshot(ctx, workspaceSlug)
	if err != nil {
		return domainsync.InstanceSnapshot{}, nil, err
	}
	return domainSnap, nil, nil
}

func (b *syncBridge) importIntoEndpoint(
	ctx context.Context,
	ep syncEndpoint,
	domainSnap domainsync.InstanceSnapshot,
	pbSnap *flowsk_sync_pb.InstanceSnapshot,
	workspaceSlug string,
	dryRun bool,
) (cli.SyncImportView, error) {
	if ep.isRemote() {
		cliClient, err := openRemoteSyncClient(ep)
		if err != nil {
			return cli.SyncImportView{}, err
		}
		if pbSnap == nil {
			pbSnap = domainSnap.ToProto()
		}
		resp, err := cliClient.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
			Snapshot:      pbSnap,
			WorkspaceSlug: workspaceSlug,
			DryRun:        dryRun,
		}))
		if err != nil {
			return cli.SyncImportView{}, err
		}
		return protoImportRespToCLI(resp.Msg), nil
	}

	if dryRun && !ep.exists {
		return simulateImportIntoEmptySQLite(ctx, domainSnap, workspaceSlug)
	}

	svc, cleanup, err := b.openLocalSyncService(ctx, ep.dbPath, dryRun)
	if err != nil {
		return cli.SyncImportView{}, err
	}
	defer cleanup()

	res, err := svc.ImportSnapshot(ctx, domainSnap, domainsync.ImportOptions{
		WorkspaceSlug: workspaceSlug,
		DryRun:        dryRun,
	})
	if err != nil {
		return cli.SyncImportView{}, err
	}
	return domainImportResultToCLI(res), nil
}

func simulateImportIntoEmptySQLite(
	ctx context.Context,
	domainSnap domainsync.InstanceSnapshot,
	workspaceSlug string,
) (cli.SyncImportView, error) {
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    ":memory:",
		ForeignKeys: true,
	})
	if err != nil {
		return cli.SyncImportView{}, err
	}
	defer func() { _ = adapter.Close() }()

	if _, mErr := adapter.Migrations().Up(ctx); mErr != nil {
		return cli.SyncImportView{}, mErr
	}
	svc := domainsync.NewService(sqlite.NewSyncRepository(adapter), adapter.TxManager(), nil, version.NormalizedTag())
	res, err := svc.ImportSnapshot(ctx, domainSnap, domainsync.ImportOptions{
		WorkspaceSlug: workspaceSlug,
		DryRun:        true,
	})
	if err != nil {
		return cli.SyncImportView{}, err
	}
	return domainImportResultToCLI(res), nil
}

func createLocalPreSyncSnapshot(ctx context.Context, dbPath string) (string, error) {
	volDir := filepath.Dir(dbPath)
	vol, err := volume.NewSharedVolumeAdapterWithDB(volDir, dbPath)
	if err != nil {
		return "", fmt.Errorf("initialize pre-sync volume layout: %w", err)
	}
	if _, err := vol.EnsureLayout(ctx); err != nil {
		return "", fmt.Errorf("ensure pre-sync snapshot directory: %w", err)
	}
	meta, err := vol.Snapshots().CreateSnapshot(ctx, "pre-sync")
	if err != nil {
		return "", fmt.Errorf("create pre-sync SQLite snapshot: %w", err)
	}
	return meta.ID, nil
}

func checkSyncCtx(ctx context.Context, op string) error {
	if ctx == nil {
		return errs.Validation(op, "request context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func dirExistsOnDisk(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func protoInfoToCLI(ep syncEndpoint, workspaceSlug string, pb *flowsk_sync_pb.GetInstanceInfoResponse) cli.SyncInstanceInfoView {
	if pb == nil {
		return cli.SyncInstanceInfoView{Endpoint: ep.label, Kind: ep.kind, WorkspaceSlug: workspaceSlug}
	}
	var lastSyncedAt *time.Time
	if pb.GetLastSyncedAt() != nil && pb.GetLastSyncedAt().IsValid() {
		ts := pb.GetLastSyncedAt().AsTime().UTC()
		lastSyncedAt = &ts
	}
	return cli.SyncInstanceInfoView{
		Endpoint:                 ep.label,
		Kind:                     ep.kind,
		InstanceID:               strings.TrimSpace(pb.GetInstanceId()),
		LastSyncedFromInstanceID: strings.TrimSpace(pb.GetLastSyncedFromInstanceId()),
		LastSyncedAt:             lastSyncedAt,
		ServerVersion:            strings.TrimSpace(pb.GetServerVersion()),
		WorkspaceSlug:            workspaceSlug,
		Counts:                   protoCountsToCLI(pb.GetCounts()),
	}
}

func protoFingerprintToDomain(pb *flowsk_sync_pb.GetSyncFingerprintResponse) (domainsync.SyncFingerprint, error) {
	if pb == nil {
		return domainsync.SyncFingerprint{}, errs.New(errs.ErrPreconditionFailed, "app.Sync", "empty GetSyncFingerprint response")
	}
	instID, err := uuid.Parse(strings.TrimSpace(pb.GetInstanceId()))
	if err != nil || instID == uuid.Nil {
		return domainsync.SyncFingerprint{}, fmt.Errorf("parse remote instance_id %q: %w", pb.GetInstanceId(), err)
	}
	return domainsync.SyncFingerprint{
		InstanceID:        instID,
		WorkspaceSlug:     strings.TrimSpace(pb.GetWorkspaceSlug()),
		FingerprintSHA256: strings.TrimSpace(pb.GetFingerprintSha256()),
		Counts:            protoCountsToDomain(pb.GetCounts()),
		GeneratedAt:       syncProtoToTime(pb.GetGeneratedAt()),
	}, nil
}

func protoImportRespToCLI(pb *flowsk_sync_pb.ImportSnapshotResponse) cli.SyncImportView {
	if pb == nil {
		return cli.SyncImportView{}
	}
	return cli.SyncImportView{
		SourceInstanceID:              strings.TrimSpace(pb.GetSourceInstanceId()),
		SourceFingerprintSHA256:       strings.TrimSpace(pb.GetSourceFingerprintSha256()),
		TargetInstanceID:              strings.TrimSpace(pb.GetTargetInstanceId()),
		TargetFingerprintBeforeSHA256: strings.TrimSpace(pb.GetTargetFingerprintBeforeSha256()),
		TargetFingerprintAfterSHA256:  strings.TrimSpace(pb.GetTargetFingerprintAfterSha256()),
		Diff:                          protoDiffSummaryToCLI(pb.GetDiff()),
		DryRun:                        pb.GetDryRun(),
		Applied:                       pb.GetApplied(),
		ImportedAt:                    syncProtoToTime(pb.GetImportedAt()),
	}
}

func domainImportResultToCLI(res domainsync.ImportResult) cli.SyncImportView {
	return cli.SyncImportView{
		SourceInstanceID:              res.SourceInstanceID.String(),
		SourceFingerprintSHA256:       res.SourceFingerprintSHA256,
		TargetInstanceID:              res.TargetInstanceID.String(),
		TargetFingerprintBeforeSHA256: res.TargetFingerprintBeforeSHA256,
		TargetFingerprintAfterSHA256:  res.TargetFingerprintAfterSHA256,
		Diff:                          domainDiffSummaryToCLI(res.Diff),
		DryRun:                        res.DryRun,
		Applied:                       res.Applied,
		ImportedAt:                    res.ImportedAt,
	}
}

func domainCountsToCLI(c domainsync.EntityCounts) cli.SyncEntityCountsView {
	return cli.SyncEntityCountsView{
		Workspaces:      c.Workspaces,
		Actors:          c.Actors,
		Projects:        c.Projects,
		ProjectBindings: c.ProjectBindings,
		WorkflowStates:  c.WorkflowStates,
		Labels:          c.Labels,
		Objectives:      c.Objectives,
		Tasks:           c.Tasks,
		TaskLabels:      c.TaskLabels,
		TaskRelations:   c.TaskRelations,
		TaskComments:    c.TaskComments,
		Questions:       c.Questions,
		QuestionTasks:   c.QuestionTasks,
		ProjectDocs:     c.ProjectDocs,
		TaskDocs:        c.TaskDocs,
	}
}

func protoCountsToCLI(pb *flowsk_sync_pb.InstanceEntityCounts) cli.SyncEntityCountsView {
	return domainCountsToCLI(protoCountsToDomain(pb))
}

func protoCountsToDomain(pb *flowsk_sync_pb.InstanceEntityCounts) domainsync.EntityCounts {
	if pb == nil {
		return domainsync.EntityCounts{}
	}
	return domainsync.EntityCounts{
		Workspaces:      pb.GetWorkspaces(),
		Actors:          pb.GetActors(),
		Projects:        pb.GetProjects(),
		ProjectBindings: pb.GetProjectBindings(),
		WorkflowStates:  pb.GetWorkflowStates(),
		Labels:          pb.GetLabels(),
		Objectives:      pb.GetObjectives(),
		Tasks:           pb.GetTasks(),
		TaskLabels:      pb.GetTaskLabels(),
		TaskRelations:   pb.GetTaskRelations(),
		TaskComments:    pb.GetTaskComments(),
		Questions:       pb.GetQuestions(),
		QuestionTasks:   pb.GetQuestionTasks(),
		ProjectDocs:     pb.GetProjectDocs(),
		TaskDocs:        pb.GetTaskDocs(),
	}
}

func domainDiffSummaryToCLI(d domainsync.SyncDiffSummary) cli.SyncDiffSummaryView {
	toView := func(c domainsync.EntityDiffCounts) cli.SyncEntityDiffCountsView {
		return cli.SyncEntityDiffCountsView{
			Created: c.Created,
			Updated: c.Updated,
			Deleted: c.Deleted,
		}
	}
	return cli.SyncDiffSummaryView{
		Created:         d.Created,
		Updated:         d.Updated,
		Deleted:         d.Deleted,
		Workspaces:      toView(d.Workspaces),
		Actors:          toView(d.Actors),
		Projects:        toView(d.Projects),
		ProjectBindings: toView(d.ProjectBindings),
		WorkflowStates:  toView(d.WorkflowStates),
		Labels:          toView(d.Labels),
		Objectives:      toView(d.Objectives),
		Tasks:           toView(d.Tasks),
		TaskLabels:      toView(d.TaskLabels),
		TaskRelations:   toView(d.TaskRelations),
		TaskComments:    toView(d.TaskComments),
		Questions:       toView(d.Questions),
		QuestionTasks:   toView(d.QuestionTasks),
		ProjectDocs:     toView(d.ProjectDocs),
		TaskDocs:        toView(d.TaskDocs),
		SampleKeys:      append([]string(nil), d.SampleKeys...),
	}
}

func protoDiffSummaryToCLI(pb *flowsk_sync_pb.SyncDiffSummary) cli.SyncDiffSummaryView {
	if pb == nil {
		return cli.SyncDiffSummaryView{}
	}
	toView := func(c *flowsk_sync_pb.SyncEntityDiffCounts) cli.SyncEntityDiffCountsView {
		if c == nil {
			return cli.SyncEntityDiffCountsView{}
		}
		return cli.SyncEntityDiffCountsView{
			Created: c.GetCreated(),
			Updated: c.GetUpdated(),
			Deleted: c.GetDeleted(),
		}
	}
	return cli.SyncDiffSummaryView{
		Created:         pb.GetCreated(),
		Updated:         pb.GetUpdated(),
		Deleted:         pb.GetDeleted(),
		Workspaces:      toView(pb.GetWorkspaces()),
		Actors:          toView(pb.GetActors()),
		Projects:        toView(pb.GetProjects()),
		ProjectBindings: toView(pb.GetProjectBindings()),
		WorkflowStates:  toView(pb.GetWorkflowStates()),
		Labels:          toView(pb.GetLabels()),
		Objectives:      toView(pb.GetObjectives()),
		Tasks:           toView(pb.GetTasks()),
		TaskLabels:      toView(pb.GetTaskLabels()),
		TaskRelations:   toView(pb.GetTaskRelations()),
		TaskComments:    toView(pb.GetTaskComments()),
		Questions:       toView(pb.GetQuestions()),
		QuestionTasks:   toView(pb.GetQuestionTasks()),
		ProjectDocs:     toView(pb.GetProjectDocs()),
		TaskDocs:        toView(pb.GetTaskDocs()),
		SampleKeys:      append([]string(nil), pb.GetSampleKeys()...),
	}
}

func protoSnapshotToDomain(op string, pb *flowsk_sync_pb.InstanceSnapshot) (domainsync.InstanceSnapshot, error) {
	if pb == nil {
		return domainsync.InstanceSnapshot{}, errs.Validation(op, "snapshot is required")
	}
	instanceID, err := parseRequiredSyncUUID(op, "snapshot.instance_id", pb.GetInstanceId())
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	out := domainsync.InstanceSnapshot{
		InstanceID:        instanceID,
		WorkspaceSlug:     strings.TrimSpace(pb.GetWorkspaceSlug()),
		FingerprintSHA256: strings.TrimSpace(pb.GetFingerprintSha256()),
		ExportedAt:        syncProtoToTime(pb.GetExportedAt()),
		Counts:            protoCountsToDomain(pb.GetCounts()),
		Workspaces:        make([]domainsync.WorkspaceRow, 0, len(pb.GetWorkspaces())),
		Actors:            make([]domainsync.ActorRow, 0, len(pb.GetActors())),
		Projects:          make([]domainsync.ProjectRow, 0, len(pb.GetProjects())),
		ProjectBindings:   make([]domainsync.ProjectBindingRow, 0, len(pb.GetProjectBindings())),
		WorkflowStates:    make([]domainsync.WorkflowStateRow, 0, len(pb.GetWorkflowStates())),
		Labels:            make([]domainsync.LabelRow, 0, len(pb.GetLabels())),
		Objectives:        make([]domainsync.ObjectiveRow, 0, len(pb.GetObjectives())),
		Tasks:             make([]domainsync.TaskRow, 0, len(pb.GetTasks())),
		TaskLabels:        make([]domainsync.TaskLabelRow, 0, len(pb.GetTaskLabels())),
		TaskRelations:     make([]domainsync.TaskRelationRow, 0, len(pb.GetTaskRelations())),
		TaskComments:      make([]domainsync.TaskCommentRow, 0, len(pb.GetTaskComments())),
		Questions:         make([]domainsync.QuestionRow, 0, len(pb.GetQuestions())),
		QuestionTasks:     make([]domainsync.QuestionTaskRow, 0, len(pb.GetQuestionTasks())),
		ProjectDocs:       make([]domainsync.DocRecord, 0, len(pb.GetProjectDocs())),
		TaskDocs:          make([]domainsync.DocRecord, 0, len(pb.GetTaskDocs())),
	}

	for i, w := range pb.GetWorkspaces() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("workspaces[%d].id", i), w.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Workspaces = append(out.Workspaces, domainsync.WorkspaceRow{
			ID:          id,
			Slug:        w.GetSlug(),
			Name:        w.GetName(),
			Description: w.GetDescription(),
			CreatedAt:   syncProtoToTime(w.GetCreatedAt()),
			UpdatedAt:   syncProtoToTime(w.GetUpdatedAt()),
			DeletedAt:   syncProtoToTimePtr(w.GetDeletedAt()),
		})
	}

	for i, a := range pb.GetActors() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("actors[%d].id", i), a.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("actors[%d].workspace_id", i), a.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Actors = append(out.Actors, domainsync.ActorRow{
			ID:               id,
			WorkspaceID:      wsID,
			Handle:           a.GetHandle(),
			DisplayName:      a.GetDisplayName(),
			Kind:             a.GetKind(),
			HarnessHint:      a.GetHarnessHint(),
			CapabilitiesJSON: a.GetCapabilitiesJson(),
			CreatedAt:        syncProtoToTime(a.GetCreatedAt()),
			UpdatedAt:        syncProtoToTime(a.GetUpdatedAt()),
			DeletedAt:        syncProtoToTimePtr(a.GetDeletedAt()),
		})
	}

	for i, p := range pb.GetProjects() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("projects[%d].id", i), p.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("projects[%d].workspace_id", i), p.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("projects[%d].created_by_actor_id", i), p.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Projects = append(out.Projects, domainsync.ProjectRow{
			ID:               id,
			WorkspaceID:      wsID,
			KeyPrefix:        p.GetKeyPrefix(),
			Slug:             p.GetSlug(),
			Name:             p.GetName(),
			Description:      p.GetDescription(),
			Status:           p.GetStatus(),
			IssueCounter:     p.GetIssueCounter(),
			CreatedByActorID: createdBy,
			HasMarkdownDoc:   p.GetHasMarkdownDoc(),
			CreatedAt:        syncProtoToTime(p.GetCreatedAt()),
			UpdatedAt:        syncProtoToTime(p.GetUpdatedAt()),
			DeletedAt:        syncProtoToTimePtr(p.GetDeletedAt()),
		})
	}

	for i, b := range pb.GetProjectBindings() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("project_bindings[%d].id", i), b.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("project_bindings[%d].workspace_id", i), b.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		parentID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("project_bindings[%d].parent_project_id", i), b.GetParentProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		childID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("project_bindings[%d].child_project_id", i), b.GetChildProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("project_bindings[%d].created_by_actor_id", i), b.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.ProjectBindings = append(out.ProjectBindings, domainsync.ProjectBindingRow{
			ID:               id,
			WorkspaceID:      wsID,
			ParentProjectID:  parentID,
			ChildProjectID:   childID,
			ScopeSubpath:     b.GetScopeSubpath(),
			CreatedByActorID: createdBy,
			CreatedAt:        syncProtoToTime(b.GetCreatedAt()),
			UpdatedAt:        syncProtoToTime(b.GetUpdatedAt()),
		})
	}

	for i, ws := range pb.GetWorkflowStates() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("workflow_states[%d].id", i), ws.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("workflow_states[%d].workspace_id", i), ws.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("workflow_states[%d].project_id", i), ws.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.WorkflowStates = append(out.WorkflowStates, domainsync.WorkflowStateRow{
			ID:          id,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Name:        ws.GetName(),
			Category:    ws.GetCategory(),
			Position:    ws.GetPosition(),
			Color:       ws.GetColor(),
			IsDefault:   ws.GetIsDefault(),
			CreatedAt:   syncProtoToTime(ws.GetCreatedAt()),
			UpdatedAt:   syncProtoToTime(ws.GetUpdatedAt()),
			DeletedAt:   syncProtoToTimePtr(ws.GetDeletedAt()),
		})
	}

	for i, l := range pb.GetLabels() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("labels[%d].id", i), l.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("labels[%d].workspace_id", i), l.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("labels[%d].project_id", i), l.ProjectId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Labels = append(out.Labels, domainsync.LabelRow{
			ID:          id,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Name:        l.GetName(),
			Color:       l.GetColor(),
			Description: l.GetDescription(),
			CreatedAt:   syncProtoToTime(l.GetCreatedAt()),
			UpdatedAt:   syncProtoToTime(l.GetUpdatedAt()),
			DeletedAt:   syncProtoToTimePtr(l.GetDeletedAt()),
		})
	}

	for i, o := range pb.GetObjectives() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("objectives[%d].id", i), o.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("objectives[%d].workspace_id", i), o.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("objectives[%d].project_id", i), o.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		parentID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("objectives[%d].parent_objective_id", i), o.ParentObjectiveId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("objectives[%d].created_by_actor_id", i), o.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Objectives = append(out.Objectives, domainsync.ObjectiveRow{
			ID:                id,
			WorkspaceID:       wsID,
			ProjectID:         projID,
			ParentObjectiveID: parentID,
			Title:             o.GetTitle(),
			Description:       o.GetDescription(),
			Kind:              o.GetKind(),
			Status:            o.GetStatus(),
			StartsAt:          syncProtoToTimePtr(o.GetStartsAt()),
			TargetDate:        syncProtoToTimePtr(o.GetTargetDate()),
			CreatedByActorID:  createdBy,
			CreatedAt:         syncProtoToTime(o.GetCreatedAt()),
			UpdatedAt:         syncProtoToTime(o.GetUpdatedAt()),
			DeletedAt:         syncProtoToTimePtr(o.GetDeletedAt()),
		})
	}

	for i, t := range pb.GetTasks() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("tasks[%d].id", i), t.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("tasks[%d].workspace_id", i), t.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("tasks[%d].project_id", i), t.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		objID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("tasks[%d].objective_id", i), t.ObjectiveId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		parentID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("tasks[%d].parent_task_id", i), t.ParentTaskId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		stateID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("tasks[%d].state_id", i), t.GetStateId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		repID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("tasks[%d].reporter_actor_id", i), t.ReporterActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		assID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("tasks[%d].assignee_actor_id", i), t.AssigneeActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		claimedID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("tasks[%d].claimed_by_actor_id", i), t.ClaimedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Tasks = append(out.Tasks, domainsync.TaskRow{
			ID:                 id,
			WorkspaceID:        wsID,
			ProjectID:          projID,
			ObjectiveID:        objID,
			ParentTaskID:       parentID,
			StateID:            stateID,
			SequenceNumber:     t.GetSequenceNumber(),
			Identifier:         t.GetIdentifier(),
			Kind:               t.GetKind(),
			Priority:           t.GetPriority(),
			Title:              t.GetTitle(),
			Description:        t.GetDescription(),
			AcceptanceCriteria: t.GetAcceptanceCriteria(),
			EstimatePoints:     cloneSyncInt32Ptr(t.EstimatePoints),
			ReporterActorID:    repID,
			AssigneeActorID:    assID,
			ClaimedByActorID:   claimedID,
			ClaimToken:         cloneSyncStringPtr(t.ClaimToken),
			ClaimExpiresAt:     syncProtoToTimePtr(t.GetClaimExpiresAt()),
			CompletedAt:        syncProtoToTimePtr(t.GetCompletedAt()),
			HasMarkdownDoc:     t.GetHasMarkdownDoc(),
			ExternalID:              cloneSyncStringPtr(t.ExternalId),
			LastSignalAt:            syncProtoToTimePtr(t.GetLastSignalAt()),
			ExternalProvider:        cloneSyncStringPtr(t.ExternalProvider),
			ExternalURL:             cloneSyncStringPtr(t.ExternalUrl),
			ExternalStatus:          cloneSyncStringPtr(t.ExternalStatus),
			ExternalUpdatedAt:       syncProtoToTimePtr(t.GetExternalUpdatedAt()),
			LastSyncedAt:            syncProtoToTimePtr(t.GetLastSyncedAt()),
			ExternalContentHash:     cloneSyncStringPtr(t.ExternalContentHash),
			ExternalUpstreamDrifted: t.GetExternalUpstreamDrifted(),
			CreatedAt:               syncProtoToTime(t.GetCreatedAt()),
			UpdatedAt:          syncProtoToTime(t.GetUpdatedAt()),
			DeletedAt:          syncProtoToTimePtr(t.GetDeletedAt()),
		})
	}

	for i, tl := range pb.GetTaskLabels() {
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_labels[%d].workspace_id", i), tl.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		taskID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_labels[%d].task_id", i), tl.GetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		labelID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_labels[%d].label_id", i), tl.GetLabelId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.TaskLabels = append(out.TaskLabels, domainsync.TaskLabelRow{
			WorkspaceID: wsID,
			TaskID:      taskID,
			LabelID:     labelID,
			CreatedAt:   syncProtoToTime(tl.GetCreatedAt()),
		})
	}

	for i, tr := range pb.GetTaskRelations() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_relations[%d].id", i), tr.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_relations[%d].workspace_id", i), tr.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		srcID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_relations[%d].source_task_id", i), tr.GetSourceTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		tgtID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_relations[%d].target_task_id", i), tr.GetTargetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("task_relations[%d].created_by_actor_id", i), tr.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.TaskRelations = append(out.TaskRelations, domainsync.TaskRelationRow{
			ID:               id,
			WorkspaceID:      wsID,
			SourceTaskID:     srcID,
			TargetTaskID:     tgtID,
			RelationType:     tr.GetRelationType(),
			CreatedByActorID: createdBy,
			CreatedAt:        syncProtoToTime(tr.GetCreatedAt()),
		})
	}

	for i, tc := range pb.GetTaskComments() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_comments[%d].id", i), tc.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_comments[%d].workspace_id", i), tc.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		taskID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_comments[%d].task_id", i), tc.GetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		authorID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("task_comments[%d].author_actor_id", i), tc.GetAuthorActorId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.TaskComments = append(out.TaskComments, domainsync.TaskCommentRow{
			ID:            id,
			WorkspaceID:   wsID,
			TaskID:        taskID,
			AuthorActorID: authorID,
			Kind:          tc.GetKind(),
			Body:          tc.GetBody(),
			MetadataJSON:  tc.GetMetadataJson(),
			CreatedAt:     syncProtoToTime(tc.GetCreatedAt()),
			UpdatedAt:     syncProtoToTime(tc.GetUpdatedAt()),
			DeletedAt:     syncProtoToTimePtr(tc.GetDeletedAt()),
		})
	}

	for i, q := range pb.GetQuestions() {
		id, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("questions[%d].id", i), q.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("questions[%d].workspace_id", i), q.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("questions[%d].project_id", i), q.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		objID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("questions[%d].objective_id", i), q.ObjectiveId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		taskID, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("questions[%d].task_id", i), q.TaskId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		askedBy, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("questions[%d].asked_by_actor_id", i), q.AskedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		answeredBy, pErr := parseOptionalSyncUUID(op, fmt.Sprintf("questions[%d].answered_by_actor_id", i), q.AnsweredByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Questions = append(out.Questions, domainsync.QuestionRow{
			ID:                id,
			WorkspaceID:       wsID,
			ProjectID:         projID,
			ObjectiveID:       objID,
			TaskID:            taskID,
			SequenceNumber:    q.GetSequenceNumber(),
			Identifier:        q.GetIdentifier(),
			Title:             q.GetTitle(),
			Context:           q.GetContext(),
			Status:            q.GetStatus(),
			PriorityRank:      q.GetPriorityRank(),
			Answer:                q.GetAnswer(),
			AnswerMode:            q.GetAnswerMode(),
			OptionsJSON:           q.GetOptionsJson(),
			AllowCustomAnswer:     q.GetAllowCustomAnswer(),
			SelectedOptionIDsJSON: q.GetSelectedOptionIdsJson(),
			AskedByActorID:        askedBy,
			AnsweredByActorID:     answeredBy,
			AnsweredAt:            syncProtoToTimePtr(q.GetAnsweredAt()),
			SubmittedAt:           syncProtoToTimePtr(q.GetSubmittedAt()),
			SubmittedNote:         q.GetSubmittedNote(),
			ExternalProvider:      q.GetExternalProvider(),
			ExternalTaskID:        q.GetExternalTaskId(),
			ExternalCommentID:     q.GetExternalCommentId(),
			ExternalCommentURL:    q.GetExternalCommentUrl(),
			ExternalRepliesJSON:   q.GetExternalRepliesJson(),
			ExternalLastSyncedAt:  syncProtoToTimePtr(q.GetExternalLastSyncedAt()),
			CreatedAt:             syncProtoToTime(q.GetCreatedAt()),
			UpdatedAt:             syncProtoToTime(q.GetUpdatedAt()),
			DeletedAt:             syncProtoToTimePtr(q.GetDeletedAt()),
		})
	}

	for i, qt := range pb.GetQuestionTasks() {
		wsID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("question_tasks[%d].workspace_id", i), qt.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		qID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("question_tasks[%d].question_id", i), qt.GetQuestionId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		tID, pErr := parseRequiredSyncUUID(op, fmt.Sprintf("question_tasks[%d].task_id", i), qt.GetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.QuestionTasks = append(out.QuestionTasks, domainsync.QuestionTaskRow{
			WorkspaceID: wsID,
			QuestionID:  qID,
			TaskID:      tID,
			CreatedAt:   syncProtoToTime(qt.GetCreatedAt()),
		})
	}

	for i, d := range pb.GetProjectDocs() {
		doc, dErr := protoDocToDomain(op, "project_docs", domainsync.DocKindProject, i, d)
		if dErr != nil {
			return domainsync.InstanceSnapshot{}, dErr
		}
		out.ProjectDocs = append(out.ProjectDocs, doc)
	}
	for i, d := range pb.GetTaskDocs() {
		doc, dErr := protoDocToDomain(op, "task_docs", domainsync.DocKindTask, i, d)
		if dErr != nil {
			return domainsync.InstanceSnapshot{}, dErr
		}
		out.TaskDocs = append(out.TaskDocs, doc)
	}

	return out, nil
}

func protoDocToDomain(
	op, field string,
	kind domainsync.DocKind,
	idx int,
	pb *flowsk_sync_pb.MarkdownDocRecord,
) (domainsync.DocRecord, error) {
	if pb == nil {
		return domainsync.DocRecord{}, errs.Validation(op, fmt.Sprintf("%s[%d] must not be nil", field, idx))
	}
	wsID, err := parseRequiredSyncUUID(op, fmt.Sprintf("%s[%d].workspace_id", field, idx), pb.GetWorkspaceId())
	if err != nil {
		return domainsync.DocRecord{}, err
	}
	entityID, err := parseRequiredSyncUUID(op, fmt.Sprintf("%s[%d].entity_id", field, idx), pb.GetEntityId())
	if err != nil {
		return domainsync.DocRecord{}, err
	}
	return domainsync.DocRecord{
		Kind:        kind,
		WorkspaceID: wsID,
		EntityID:    entityID,
		Content:     pb.GetContent(),
		SHA256:      strings.TrimSpace(pb.GetSha256()),
	}, nil
}

func parseRequiredSyncUUID(op, field, raw string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, errs.Validation(op, fmt.Sprintf("invalid required UUID for %s", field), errs.FieldViolation{
			Field:       field,
			Description: "must be a valid non-nil UUID",
		})
	}
	return parsed, nil
}

func parseOptionalSyncUUID(op, field string, raw *string) (*uuid.UUID, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	parsed, err := parseRequiredSyncUUID(op, field, *raw)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func syncProtoToTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil || !ts.IsValid() {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}

func syncProtoToTimePtr(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil || !ts.IsValid() {
		return nil
	}
	t := ts.AsTime().UTC()
	return &t
}

func cloneSyncInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneSyncStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
