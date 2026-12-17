// File service_test.go verifies canonical cross-dialect SHA-256 fingerprinting,
// entity-level diffing, self-sync rejection, workspace scoping, payload bounds,
// dry-run rollback safety, and nil-safe ToProto serialization in internal/domain/sync.
package sync_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/errs"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

type fakeScope struct {
	auditEnabled bool
}

func (f fakeScope) Audit() tx.AuditRecorder       { return nil }
func (f fakeScope) IsAuditEnabled() bool          { return f.auditEnabled }
func (f fakeScope) TxHandle() tx.DialectTxHandle { return nil }

type fakeTxMgr struct {
	rolledBack bool
	committed  bool
}

func (m *fakeTxMgr) WithTransaction(ctx context.Context, fn tx.TxFunc) error {
	err := fn(ctx, fakeScope{auditEnabled: true})
	if err != nil {
		m.rolledBack = true
		return err
	}
	m.committed = true
	return nil
}

func (m *fakeTxMgr) WithNoAuditTransaction(ctx context.Context, fn tx.TxFunc) error {
	return fn(ctx, fakeScope{auditEnabled: false})
}

type fakeRepo struct {
	info        domainsync.InstanceInfo
	snapshot    domainsync.InstanceSnapshot
	importCalls int
	lastImport  domainsync.InstanceSnapshot
	lastOpts    domainsync.ImportOptions
	failImport  error
}

func (r *fakeRepo) GetInstanceInfo(_ context.Context, slug string) (domainsync.InstanceInfo, error) {
	info := r.info
	if slug != "" {
		var found bool
		for _, ws := range r.snapshot.Workspaces {
			if ws.Slug == slug && ws.DeletedAt == nil {
				id := ws.ID
				info.ScopedWorkspaceID = &id
				found = true
				break
			}
		}
		if !found {
			return domainsync.InstanceInfo{}, errs.New(errs.ErrNotFound, "fakeRepo.GetInstanceInfo", "workspace not found")
		}
	}
	return info, nil
}

func (r *fakeRepo) ExportSnapshot(_ context.Context, slug string) (domainsync.InstanceSnapshot, error) {
	snap := r.snapshot.Clone()
	snap.InstanceID = r.info.InstanceID
	if slug != "" {
		for _, ws := range snap.Workspaces {
			if ws.Slug == slug {
				snap.Workspaces = []domainsync.WorkspaceRow{ws}
				snap.WorkspaceSlug = slug
				return snap, nil
			}
		}
		return domainsync.InstanceSnapshot{}, errs.New(errs.ErrNotFound, "fakeRepo.ExportSnapshot", "workspace not found")
	}
	return snap, nil
}

func (r *fakeRepo) ImportSnapshot(_ context.Context, _ tx.Scope, source domainsync.InstanceSnapshot, opts domainsync.ImportOptions) (domainsync.RepoImportOutcome, error) {
	r.importCalls++
	r.lastImport = source.Clone()
	r.lastOpts = opts
	if r.failImport != nil {
		return domainsync.RepoImportOutcome{}, r.failImport
	}

	before := r.snapshot.Clone()
	if opts.WorkspaceSlug != "" {
		var filteredWS []domainsync.WorkspaceRow
		for _, ws := range before.Workspaces {
			if ws.Slug == opts.WorkspaceSlug {
				filteredWS = append(filteredWS, ws)
			}
		}
		before.Workspaces = filteredWS
	}

	var scopeIDs []uuid.UUID
	seen := make(map[uuid.UUID]struct{})
	for _, ws := range before.Workspaces {
		if _, ok := seen[ws.ID]; !ok {
			seen[ws.ID] = struct{}{}
			scopeIDs = append(scopeIDs, ws.ID)
		}
	}
	for _, ws := range source.Workspaces {
		if _, ok := seen[ws.ID]; !ok {
			seen[ws.ID] = struct{}{}
			scopeIDs = append(scopeIDs, ws.ID)
		}
	}

	after := source.Clone()
	after.InstanceID = r.info.InstanceID
	if !opts.DryRun {
		r.snapshot = after.Clone()
	}
	return domainsync.RepoImportOutcome{
		TargetInstanceID:  r.info.InstanceID,
		TargetBefore:      before,
		TargetAfter:       after,
		ScopeWorkspaceIDs: scopeIDs,
	}, nil
}

type fakeMDStore struct {
	projectDocs []domainsync.DocRecord
	taskDocs    []domainsync.DocRecord
	mirrorCalls int
	lastFull    bool
	lastScope   []uuid.UUID
}

func (m *fakeMDStore) ListAllWorkspaceDocs(_ context.Context, filter *uuid.UUID) ([]domainsync.DocRecord, []domainsync.DocRecord, error) {
	var p, t []domainsync.DocRecord
	for _, d := range m.projectDocs {
		if filter == nil || d.WorkspaceID == *filter {
			p = append(p, d)
		}
	}
	for _, d := range m.taskDocs {
		if filter == nil || d.WorkspaceID == *filter {
			t = append(t, d)
		}
	}
	return p, t, nil
}

func (m *fakeMDStore) MirrorWorkspaceDocs(_ context.Context, fullMirror bool, scope []uuid.UUID, projectDocs []domainsync.DocRecord, taskDocs []domainsync.DocRecord) error {
	m.mirrorCalls++
	m.lastFull = fullMirror
	m.lastScope = append([]uuid.UUID(nil), scope...)
	if fullMirror {
		m.projectDocs = append([]domainsync.DocRecord(nil), projectDocs...)
		m.taskDocs = append([]domainsync.DocRecord(nil), taskDocs...)
		return nil
	}
	scopeMap := make(map[uuid.UUID]struct{}, len(scope))
	for _, id := range scope {
		scopeMap[id] = struct{}{}
	}
	var keptP, keptT []domainsync.DocRecord
	for _, d := range m.projectDocs {
		if _, inScope := scopeMap[d.WorkspaceID]; !inScope {
			keptP = append(keptP, d)
		}
	}
	for _, d := range m.taskDocs {
		if _, inScope := scopeMap[d.WorkspaceID]; !inScope {
			keptT = append(keptT, d)
		}
	}
	m.projectDocs = append(keptP, projectDocs...)
	m.taskDocs = append(keptT, taskDocs...)
	return nil
}

func sampleSnapshot(instanceID uuid.UUID) domainsync.InstanceSnapshot {
	wsID := uuid.MustParse("00000000-0000-7000-8000-000000000001")
	actorID := uuid.MustParse("00000000-0000-7000-8000-000000000002")
	projID := uuid.MustParse("00000000-0000-7000-8000-000000000003")
	stateID := uuid.MustParse("00000000-0000-7000-8000-000000000004")
	labelID := uuid.MustParse("00000000-0000-7000-8000-000000000005")
	objID := uuid.MustParse("00000000-0000-7000-8000-000000000006")
	taskID := uuid.MustParse("00000000-0000-7000-8000-000000000007")
	commentID := uuid.MustParse("00000000-0000-7000-8000-000000000008")
	qID := uuid.MustParse("00000000-0000-7000-8000-000000000009")

	base := time.Date(2026, 12, 17, 10, 0, 0, 123000000, time.UTC)
	return domainsync.InstanceSnapshot{
		InstanceID: instanceID,
		ExportedAt: base,
		Workspaces: []domainsync.WorkspaceRow{{
			ID:        wsID,
			Slug:      "default",
			Name:      "Default Workspace",
			CreatedAt: base,
			UpdatedAt: base,
		}},
		Actors: []domainsync.ActorRow{{
			ID:               actorID,
			WorkspaceID:      wsID,
			Handle:           "alice",
			DisplayName:      "Alice",
			Kind:             "human",
			CapabilitiesJSON: `{"role":"owner","is_stub":false}`,
			CreatedAt:        base,
			UpdatedAt:        base,
		}},
		Projects: []domainsync.ProjectRow{{
			ID:               projID,
			WorkspaceID:      wsID,
			KeyPrefix:        "FLW",
			Slug:             "flowsk",
			Name:             "Flowsk",
			Status:           "active",
			IssueCounter:     1,
			CreatedByActorID: &actorID,
			HasMarkdownDoc:   true,
			CreatedAt:        base,
			UpdatedAt:        base,
		}},
		WorkflowStates: []domainsync.WorkflowStateRow{{
			ID:          stateID,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Name:        "Todo",
			Category:    "unstarted",
			Position:    20,
			Color:       "#3B82F6",
			IsDefault:   true,
			CreatedAt:   base,
			UpdatedAt:   base,
		}},
		Labels: []domainsync.LabelRow{{
			ID:          labelID,
			WorkspaceID: wsID,
			ProjectID:   &projID,
			Name:        "sync",
			Color:       "#10B981",
			CreatedAt:   base,
			UpdatedAt:   base,
		}},
		Objectives: []domainsync.ObjectiveRow{{
			ID:               objID,
			WorkspaceID:      wsID,
			ProjectID:        projID,
			Title:            "Sync Goal",
			Kind:             "goal",
			Status:           "active",
			CreatedByActorID: &actorID,
			CreatedAt:        base,
			UpdatedAt:        base,
		}},
		Tasks: []domainsync.TaskRow{{
			ID:              taskID,
			WorkspaceID:     wsID,
			ProjectID:       projID,
			ObjectiveID:     &objID,
			StateID:         stateID,
			SequenceNumber:  1,
			Identifier:      "FLW-1",
			Kind:            "feature",
			Priority:        1,
			Title:           "Build Sync Engine",
			ReporterActorID: &actorID,
			HasMarkdownDoc:  true,
			CreatedAt:       base,
			UpdatedAt:       base,
		}},
		TaskLabels: []domainsync.TaskLabelRow{{
			WorkspaceID: wsID,
			TaskID:      taskID,
			LabelID:     labelID,
			CreatedAt:   base,
		}},
		TaskComments: []domainsync.TaskCommentRow{{
			ID:            commentID,
			WorkspaceID:   wsID,
			TaskID:        taskID,
			AuthorActorID: actorID,
			Kind:          "comment",
			Body:          "Initial spec ready",
			MetadataJSON:  `{"domain_kind":"note","author_handle":"alice"}`,
			CreatedAt:     base,
			UpdatedAt:     base,
		}},
		Questions: []domainsync.QuestionRow{{
			ID:             qID,
			WorkspaceID:    wsID,
			ProjectID:      projID,
			ObjectiveID:    &objID,
			SequenceNumber: 1,
			Identifier:     "FLW-Q1",
			Title:          "Scope?",
			Status:         "answered",
			PriorityRank:   1,
			Answer:         "Full mirror",
			AskedByActorID: &actorID,
			AnsweredAt:     &base,
			CreatedAt:      base,
			UpdatedAt:      base,
		}},
		ProjectDocs: []domainsync.DocRecord{{
			Kind:        domainsync.DocKindProject,
			WorkspaceID: wsID,
			EntityID:    projID,
			Content:     "# Flowsk Architecture",
		}},
		TaskDocs: []domainsync.DocRecord{{
			Kind:        domainsync.DocKindTask,
			WorkspaceID: wsID,
			EntityID:    taskID,
			Content:     "# FLW-1 Spec",
		}},
	}
}

func TestComputeFingerprint_CrossDialectCanonicalParity(t *testing.T) {
	t.Parallel()

	sqliteSnap := sampleSnapshot(uuid.New())
	pgSnap := sampleSnapshot(uuid.New()) // Distinct instance_id!

	// Populate all 7 external task metadata columns with UTC millisecond vs microsecond+offset timestamps.
	extProv := "clickup"
	extURL := "https://app.clickup.com/t/869abc"
	extStatus := "in progress"
	extHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	sqliteBase := sqliteSnap.Tasks[0].CreatedAt
	sqliteSnap.Tasks[0].ExternalProvider = &extProv
	sqliteSnap.Tasks[0].ExternalURL = &extURL
	sqliteSnap.Tasks[0].ExternalStatus = &extStatus
	sqliteSnap.Tasks[0].ExternalUpdatedAt = &sqliteBase
	sqliteSnap.Tasks[0].LastSyncedAt = &sqliteBase
	sqliteSnap.Tasks[0].ExternalContentHash = &extHash
	sqliteSnap.Tasks[0].ExternalUpstreamDrifted = true

	// Simulate PostgreSQL JSONB reformatting (different key order + spaces),
	// microsecond timestamps (.123456 vs .123000), timezone offset, and distinct ExportedAt.
	locPlus2 := time.FixedZone("UTC+2", 2*3600)
	pgBaseMicro := time.Date(2026, 12, 17, 10, 0, 0, 123456000, time.UTC).In(locPlus2)
	pgSnap.ExportedAt = time.Now().UTC().Add(5 * time.Hour)
	pgSnap.WorkspaceSlug = "ignored-for-hash"
	pgSnap.Workspaces[0].CreatedAt = pgBaseMicro
	pgSnap.Actors[0].CapabilitiesJSON = ` { "is_stub" : false , "role" : "owner" } `
	pgSnap.TaskComments[0].MetadataJSON = `{"author_handle": "alice", "domain_kind": "note"}`
	pgSnap.Questions[0].AnsweredAt = &pgBaseMicro
	pgProv := "clickup"
	pgURL := "https://app.clickup.com/t/869abc"
	pgStatus := "in progress"
	pgHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pgSnap.Tasks[0].ExternalProvider = &pgProv
	pgSnap.Tasks[0].ExternalURL = &pgURL
	pgSnap.Tasks[0].ExternalStatus = &pgStatus
	pgSnap.Tasks[0].ExternalUpdatedAt = &pgBaseMicro
	pgSnap.Tasks[0].LastSyncedAt = &pgBaseMicro
	pgSnap.Tasks[0].ExternalContentHash = &pgHash
	pgSnap.Tasks[0].ExternalUpstreamDrifted = true

	fpSQLite := domainsync.ComputeFingerprint(sqliteSnap)
	fpPG := domainsync.ComputeFingerprint(pgSnap)

	if fpSQLite == "" || fpSQLite != fpPG {
		t.Fatalf("cross-dialect fingerprints diverged: sqlite=%s postgres=%s", fpSQLite, fpPG)
	}

	// Mutating any mirrored field, external sync column, or Markdown doc content MUST alter the fingerprint.
	mutatedTask := sqliteSnap.Clone()
	mutatedTask.Tasks[0].Title = "Changed Title"
	if fp := domainsync.ComputeFingerprint(mutatedTask); fp == fpSQLite {
		t.Fatal("expected task title change to alter fingerprint")
	}

	mutatedExt := sqliteSnap.Clone()
	newExtStatus := "complete"
	mutatedExt.Tasks[0].ExternalStatus = &newExtStatus
	if fp := domainsync.ComputeFingerprint(mutatedExt); fp == fpSQLite {
		t.Fatal("expected external_status change to alter fingerprint")
	}

	mutatedDrift := sqliteSnap.Clone()
	mutatedDrift.Tasks[0].ExternalUpstreamDrifted = false
	if fp := domainsync.ComputeFingerprint(mutatedDrift); fp == fpSQLite {
		t.Fatal("expected external_upstream_drifted change to alter fingerprint")
	}

	mutatedDoc := sqliteSnap.Clone()
	mutatedDoc.TaskDocs[0].Content = "# FLW-1 Spec v2"
	if fp := domainsync.ComputeFingerprint(mutatedDoc); fp == fpSQLite {
		t.Fatal("expected markdown doc content change to alter fingerprint")
	}
}

func TestComputeDiff_CreatedUpdatedDeleted(t *testing.T) {
	t.Parallel()

	src := sampleSnapshot(uuid.New())
	tgt := src.Clone()
	tgt.InstanceID = uuid.New()

	// Add an extra task to src (+created), mutate comment in src (~updated),
	// and keep an extra question in tgt (-deleted).
	extraTask := src.Tasks[0]
	extraTask.ID = uuid.MustParse("00000000-0000-7000-8000-000000000099")
	extraTask.SequenceNumber = 2
	extraTask.Identifier = "FLW-2"
	src.Tasks = append(src.Tasks, extraTask)

	src.TaskComments[0].Body = "Updated comment"

	extraQuestion := tgt.Questions[0]
	extraQuestion.ID = uuid.MustParse("00000000-0000-7000-8000-000000000098")
	extraQuestion.SequenceNumber = 2
	extraQuestion.Identifier = "FLW-Q2"
	tgt.Questions = append(tgt.Questions, extraQuestion)

	diff := domainsync.ComputeDiff(src, tgt)
	if diff.Created != 1 || diff.Updated != 1 || diff.Deleted != 1 {
		t.Fatalf("unexpected diff totals: %+v", diff)
	}
	if diff.Tasks.Created != 1 || diff.TaskComments.Updated != 1 || diff.Questions.Deleted != 1 {
		t.Fatalf("unexpected per-entity diff: %+v", diff)
	}
	joined := strings.Join(diff.SampleKeys, ",")
	if !strings.Contains(joined, "+task:FLW-2") || !strings.Contains(joined, "-question:FLW-Q2") {
		t.Fatalf("unexpected SampleKeys: %v", diff.SampleKeys)
	}
}

func TestService_ImportSnapshotValidationDryRunAndCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	targetID := uuid.MustParse("11111111-1111-7111-8111-111111111111")
	sourceID := uuid.MustParse("22222222-2222-7222-8222-222222222222")

	repo := &fakeRepo{
		info: domainsync.InstanceInfo{
			InstanceID:    targetID,
			ServerVersion: "v1.2.0",
		},
	}
	txMgr := &fakeTxMgr{}
	mdStore := &fakeMDStore{}
	svc := domainsync.NewService(repo, txMgr, mdStore, "v1.2.0")

	// 1. Self-sync rejection.
	selfSnap := sampleSnapshot(targetID)
	if _, err := svc.ImportSnapshot(ctx, selfSnap, domainsync.ImportOptions{}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation on self-sync, got %v", err)
	}
	if repo.importCalls != 0 {
		t.Fatal("repo.ImportSnapshot must not be invoked on self-sync")
	}

	// 2. DryRun rolls back SQL cleanly and touches zero mdstore files.
	srcSnap := sampleSnapshot(sourceID)
	drRes, err := svc.ImportSnapshot(ctx, srcSnap, domainsync.ImportOptions{DryRun: true})
	if err != nil {
		t.Fatalf("ImportSnapshot(DryRun): %v", err)
	}
	if !drRes.DryRun || drRes.Applied {
		t.Fatalf("expected DryRun=true, Applied=false, got %+v", drRes)
	}
	if !txMgr.rolledBack || txMgr.committed {
		t.Fatalf("expected transaction rolled back on DryRun, got %+v", txMgr)
	}
	if mdStore.mirrorCalls != 0 || len(mdStore.taskDocs) != 0 {
		t.Fatalf("mdStore must not be mutated during DryRun, calls=%d", mdStore.mirrorCalls)
	}
	if drRes.Diff.Created == 0 || drRes.TargetFingerprintAfterSHA256 != drRes.SourceFingerprintSHA256 {
		t.Fatalf("unexpected dry-run diff/fingerprint: %+v", drRes)
	}

	// 3. Apply commits SQL and mirrors mdstore files after commit.
	txMgr.rolledBack = false
	res, err := svc.ImportSnapshot(ctx, srcSnap, domainsync.ImportOptions{DryRun: false})
	if err != nil {
		t.Fatalf("ImportSnapshot(apply): %v", err)
	}
	if res.DryRun || !res.Applied || !txMgr.committed {
		t.Fatalf("expected committed apply result, got %+v (tx=%+v)", res, txMgr)
	}
	if mdStore.mirrorCalls != 1 || !mdStore.lastFull || len(mdStore.taskDocs) != 1 || len(mdStore.projectDocs) != 1 {
		t.Fatalf("expected mdStore mirrored once post-commit, got calls=%d full=%v p=%d t=%d",
			mdStore.mirrorCalls, mdStore.lastFull, len(mdStore.projectDocs), len(mdStore.taskDocs))
	}
	if res.TargetFingerprintAfterSHA256 != domainsync.ComputeFingerprint(srcSnap) {
		t.Fatalf("after fingerprint mismatch: got %s, want %s", res.TargetFingerprintAfterSHA256, domainsync.ComputeFingerprint(srcSnap))
	}

	// 4. Missing workspace_slug in source fails with ErrNotFound.
	if _, err := svc.ImportSnapshot(ctx, srcSnap, domainsync.ImportOptions{WorkspaceSlug: "nonexistent"}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing workspace_slug, got %v", err)
	}

	// 5. Nil-safe ToProto coverage.
	var nilSnap *domainsync.InstanceSnapshot
	if nilSnap.ToProto() != nil {
		t.Fatal("expected nil ToProto on nil *InstanceSnapshot")
	}
	pbSnap := srcSnap.ToProto()
	if pbSnap == nil || pbSnap.GetInstanceId() != sourceID.String() || len(pbSnap.GetTasks()) != 1 {
		t.Fatalf("unexpected ToProto snapshot: %+v", pbSnap)
	}

	// 6. Reject malicious ExternalURL (javascript:) and invalid ExternalProvider in TaskRow.
	repo.importCalls = 0
	badURLSnap := sampleSnapshot(sourceID)
	badURL := "javascript:alert(1)"
	badURLSnap.Tasks[0].ExternalURL = &badURL
	if _, err := svc.ImportSnapshot(ctx, badURLSnap, domainsync.ImportOptions{}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for javascript: ExternalURL, got %v", err)
	}
	if repo.importCalls != 0 {
		t.Fatal("repo.ImportSnapshot must not be invoked on invalid ExternalURL")
	}

	badProvSnap := sampleSnapshot(sourceID)
	badProv := "clickup/invalid!"
	badProvSnap.Tasks[0].ExternalProvider = &badProv
	if _, err := svc.ImportSnapshot(ctx, badProvSnap, domainsync.ImportOptions{}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid ExternalProvider, got %v", err)
	}
	if repo.importCalls != 0 {
		t.Fatal("repo.ImportSnapshot must not be invoked on invalid ExternalProvider")
	}
}
