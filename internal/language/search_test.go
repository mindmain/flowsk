// File search_test.go verifies GitHub/Linear-style structured search query
// parsing, state/status/tag/actor/priority/is-filter normalization, free-text
// matching, and Cloudflare Code Mode progressive SDK catalog discovery.
package language_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/language"
)

// TestParseSearchQuery_GitHubAndLinearStyleFilters verifies structured filter
// tokens, #tag/@actor shorthands, quoted phrases, and open/done presets.
func TestParseSearchQuery_GitHubAndLinearStyleFilters(t *testing.T) {
	t.Parallel()

	q := language.ParseSearchQuery(`state:done,in-progress #storage label:rpc @claude-dev obj:v1-launch prio:high is:blocked "sqlite wal" migration`)

	if !slices.Contains(q.Statuses, task.StatusDone) || !slices.Contains(q.Statuses, task.StatusInProgress) {
		t.Fatalf("expected StatusDone and StatusInProgress in Statuses, got %v", q.Statuses)
	}
	if !slices.Contains(q.Tags, "storage") || !slices.Contains(q.Tags, "rpc") {
		t.Fatalf("expected storage and rpc in Tags, got %v", q.Tags)
	}
	if q.Actor != "claude-dev" {
		t.Fatalf("expected Actor claude-dev, got %q", q.Actor)
	}
	if q.Objective != "v1-launch" {
		t.Fatalf("expected Objective v1-launch, got %q", q.Objective)
	}
	if q.Priority == nil || *q.Priority != task.PriorityHigh {
		t.Fatalf("expected PriorityHigh, got %v", q.Priority)
	}
	if q.Blocked == nil || !*q.Blocked {
		t.Fatalf("expected Blocked=true from is:blocked, got %v", q.Blocked)
	}
	if !slices.Equal(q.Terms, []string{"sqlite wal", "migration"}) {
		t.Fatalf("expected Terms [\"sqlite wal\", \"migration\"], got %v", q.Terms)
	}
}

// TestParseSearchQuery_IsOpenDoneClaimedAndScope verifies `is:open`, `is:done`,
// `is:claimed`, `is:unclaimed`, and `type:sdk` progressive discovery routing.
func TestParseSearchQuery_IsOpenDoneClaimedAndScope(t *testing.T) {
	t.Parallel()

	openQ := language.ParseSearchQuery("is:open is:unclaimed")
	if openQ.Claimed == nil || *openQ.Claimed {
		t.Fatalf("expected Claimed=false for is:unclaimed, got %v", openQ.Claimed)
	}
	if slices.Contains(openQ.Statuses, task.StatusDone) || !slices.Contains(openQ.Statuses, task.StatusInProgress) {
		t.Fatalf("expected non-terminal statuses for is:open, got %v", openQ.Statuses)
	}

	sdkQ := language.ParseSearchQuery("type:sdk claim lease")
	if sdkQ.Scope != language.SearchScopeSDK {
		t.Fatalf("expected SearchScopeSDK, got %q", sdkQ.Scope)
	}
	hits := language.SearchCodeModeSDK("claim")
	if len(hits) == 0 {
		t.Fatal("expected SDK search for 'claim' to return matching flowsk.tasks.* methods")
	}
	foundClaim := false
	for _, h := range hits {
		if strings.Contains(h.Name, "flowsk.tasks.claim") {
			foundClaim = true
			break
		}
	}
	if !foundClaim {
		t.Fatalf("expected flowsk.tasks.claim in SDK search hits, got %+v", hits)
	}
}

// TestSearchQuery_MatchesTextFields verifies conjunctive case-insensitive
// matching across multiple candidate text fields.
func TestSearchQuery_MatchesTextFields(t *testing.T) {
	t.Parallel()

	q := language.ParseSearchQuery(`"wal mode" sqlite`)
	if !q.MatchesText("FLW-12", "Enable SQLite persistence", "Uses WAL mode for zero-lock reads") {
		t.Fatal("expected query terms to match across title and description")
	}
	if q.MatchesText("FLW-13", "Enable Postgres pool", "Uses pgxpool") {
		t.Fatal("expected query terms not to match unrelated fields")
	}
}

// TestCodeModeSDKCatalogAndSpecCompleteness verifies that every method bound in
// codemode/engine.go is present in both CodeModeSDKCatalog() and CodeModeTypeScriptSpec().
func TestCodeModeSDKCatalogAndSpecCompleteness(t *testing.T) {
	t.Parallel()

	wantMethods := []string{
		"flowsk.branch",
		"flowsk.search",
		"flowsk.board",
		"flowsk.projects.list",
		"flowsk.projects.get",
		"flowsk.projects.create",
		"flowsk.projects.bind",
		"flowsk.projects.unbind",
		"flowsk.projects.bindings",
		"flowsk.projects.getDoc",
		"flowsk.projects.setDoc",
		"flowsk.projects.deleteDoc",
		"flowsk.projects.bundle",
		"flowsk.goals.list",
		"flowsk.goals.get",
		"flowsk.goals.bundle",
		"flowsk.goals.getDoc",
		"flowsk.goals.create",
		"flowsk.goals.update",
		"flowsk.goals.close",
		"flowsk.tasks.list",
		"flowsk.tasks.search",
		"flowsk.tasks.ready",
		"flowsk.tasks.next",
		"flowsk.tasks.get",
		"flowsk.tasks.getByExternal",
		"flowsk.tasks.create",
		"flowsk.tasks.upsertExternal",
		"flowsk.tasks.update",
		"flowsk.tasks.claim",
		"flowsk.tasks.release",
		"flowsk.tasks.move",
		"flowsk.tasks.done",
		"flowsk.tasks.block",
		"flowsk.tasks.unblock",
		"flowsk.tasks.comment",
		"flowsk.tasks.getDoc",
		"flowsk.tasks.setDoc",
		"flowsk.tasks.deleteDoc",
		"flowsk.questions.ask",
		"flowsk.questions.create",
		"flowsk.questions.search",
		"flowsk.questions.get",
		"flowsk.questions.list",
		"flowsk.questions.update",
		"flowsk.questions.linkTask",
		"flowsk.questions.unlinkTask",
		"flowsk.questions.answer",
		"flowsk.questions.submit",
		"flowsk.questions.reopen",
		"flowsk.questions.dismiss",
		"flowsk.questions.delete",
		"flowsk.integrations.status",
		"flowsk.integrations.sync",
		"flowsk.snapshots.create",
		"flowsk.snapshots.list",
		"flowsk.snapshots.verify",
		"flowsk.snapshots.restore",
		"flowsk.snapshots.prune",
	}

	catalog := language.CodeModeSDKCatalog()
	catalogSet := make(map[string]bool, len(catalog))
	for _, doc := range catalog {
		catalogSet[doc.Name] = true
	}

	tsSpec := language.CodeModeTypeScriptSpec()
	for _, token := range []string{
		"questions: {",
		"includeQuestions?: boolean",
		"integrations: {",
		"snapshots: {",
		"externalProvider",
		"externalUrl",
		"externalStatus",
		"externalUpdatedAt",
		"lastSyncedAt",
		"externalUpstreamDrifted",
		"acknowledgeExternalDrift",
		"allBranches?: boolean",
		"branch?: string | null",
		"branch(): string",
	} {
		if !strings.Contains(tsSpec, token) {
			t.Errorf("CodeModeTypeScriptSpec() missing token %q", token)
		}
	}
	for _, m := range wantMethods {
		if !catalogSet[m] {
			t.Errorf("CodeModeSDKCatalog() missing method %q", m)
		}
		parts := strings.Split(m, ".")
		shortMethod := parts[len(parts)-1] + "("
		if !strings.Contains(tsSpec, shortMethod) {
			t.Errorf("CodeModeTypeScriptSpec() missing method signature %q for %q", shortMethod, m)
		}
	}
}

// TestSearchCodeModeSDK_QuestionsDiscovery verifies that progressive SDK
// discovery finds all flowsk.questions.* methods via free-text queries.
func TestSearchCodeModeSDK_QuestionsDiscovery(t *testing.T) {
	t.Parallel()

	hits := language.SearchCodeModeSDK("questions")
	hitNames := make(map[string]bool, len(hits))
	for _, h := range hits {
		hitNames[h.Name] = true
	}
	for _, want := range []string{
		"flowsk.questions.ask",
		"flowsk.questions.create",
		"flowsk.questions.search",
		"flowsk.questions.get",
		"flowsk.questions.list",
		"flowsk.questions.update",
		"flowsk.questions.linkTask",
		"flowsk.questions.unlinkTask",
		"flowsk.questions.answer",
		"flowsk.questions.submit",
		"flowsk.questions.reopen",
		"flowsk.questions.dismiss",
		"flowsk.questions.delete",
	} {
		if !hitNames[want] {
			t.Errorf("SearchCodeModeSDK(\"questions\") missing %q", want)
		}
	}

	qType := language.ParseSearchQuery("type:questions status:open,submitted,answered task:FLW-12 obj:auth-v2 token rotation")
	if qType.Scope != language.SearchScopeQuestions {
		t.Fatalf("expected SearchScopeQuestions, got %q", qType.Scope)
	}
	if !slices.Equal(qType.QuestionStatuses, []string{"open", "submitted", "answered"}) {
		t.Fatalf("expected QuestionStatuses [open submitted answered], got %v", qType.QuestionStatuses)
	}
	if qType.Task != "FLW-12" || qType.Objective != "auth-v2" {
		t.Fatalf("expected task=FLW-12 objective=auth-v2, got task=%q obj=%q", qType.Task, qType.Objective)
	}
	if !slices.Equal(qType.Terms, []string{"token", "rotation"}) {
		t.Fatalf("expected Terms [token rotation], got %v", qType.Terms)
	}

	qAlias := language.ParseSearchQuery("type:q status:external clickup")
	if qAlias.Scope != language.SearchScopeQuestions || !slices.Equal(qAlias.QuestionStatuses, []string{"submitted"}) {
		t.Fatalf("expected status:external alias to map to [submitted], got %+v", qAlias)
	}
	qIsSub := language.ParseSearchQuery("type:q is:submitted client")
	if !slices.Equal(qIsSub.QuestionStatuses, []string{"submitted"}) {
		t.Fatalf("expected is:submitted to map to [submitted], got %+v", qIsSub)
	}

	qShort := language.ParseSearchQuery("type:q status:dismissed legacy")
	if qShort.Scope != language.SearchScopeQuestions || !slices.Equal(qShort.QuestionStatuses, []string{"dismissed"}) {
		t.Fatalf("unexpected short type:q parse: %+v", qShort)
	}

	reopenHits := language.SearchCodeModeSDK("reopen")
	foundReopen := false
	for _, h := range reopenHits {
		if h.Name == "flowsk.questions.reopen" {
			foundReopen = true
			break
		}
	}
	if !foundReopen {
		t.Fatalf("expected flowsk.questions.reopen in SearchCodeModeSDK(\"reopen\"), got %+v", reopenHits)
	}
}

// TestSearchCodeModeSDK_SnapshotsDiscovery verifies that progressive SDK
// discovery finds all five flowsk.snapshots.* methods for "snapshot" queries.
func TestSearchCodeModeSDK_SnapshotsDiscovery(t *testing.T) {
	t.Parallel()

	hits := language.SearchCodeModeSDK("snapshot")
	hitNames := make(map[string]bool, len(hits))
	for _, h := range hits {
		hitNames[h.Name] = true
	}
	for _, want := range []string{
		"flowsk.snapshots.create",
		"flowsk.snapshots.list",
		"flowsk.snapshots.verify",
		"flowsk.snapshots.restore",
		"flowsk.snapshots.prune",
	} {
		if !hitNames[want] {
			t.Errorf("SearchCodeModeSDK(\"snapshot\") missing %q", want)
		}
	}
}

// TestParseSearchQuery_BranchQualifiers verifies branch:<name>, branch:all,
// branch:*, branch:none, is:unbranched, and host-path rejection fallback.
func TestParseSearchQuery_BranchQualifiers(t *testing.T) {
	t.Parallel()

	qFeat := language.ParseSearchQuery("branch:feat/branch-views state:open")
	if qFeat.Branch != "feat/branch-views" || qFeat.AllBranches || qFeat.UnbranchedOnly {
		t.Fatalf("unexpected branch qualifier parse: %+v", qFeat)
	}
	qAll := language.ParseSearchQuery("branch:all")
	if !qAll.AllBranches || qAll.Branch != "" || qAll.UnbranchedOnly {
		t.Fatalf("expected AllBranches=true for branch:all, got %+v", qAll)
	}
	qStar := language.ParseSearchQuery("branch:*")
	if !qStar.AllBranches {
		t.Fatalf("expected AllBranches=true for branch:*, got %+v", qStar)
	}
	qNone := language.ParseSearchQuery("branch:none")
	if !qNone.UnbranchedOnly || qNone.AllBranches || qNone.Branch != "" {
		t.Fatalf("expected UnbranchedOnly=true for branch:none, got %+v", qNone)
	}
	qIsUn := language.ParseSearchQuery("is:unbranched")
	if !qIsUn.UnbranchedOnly {
		t.Fatalf("expected UnbranchedOnly=true for is:unbranched, got %+v", qIsUn)
	}
	qBad := language.ParseSearchQuery("branch:/Users/alice/repo")
	if qBad.Branch != "" || !slices.Contains(qBad.Terms, "branch:/users/alice/repo") {
		t.Fatalf("expected host path branch value to fall back to literal term, got %+v", qBad)
	}
}

// TestSearchCodeModeSDK_IntegrationsDiscovery verifies that progressive SDK
// discovery finds flowsk.integrations.* and external drift helpers cleanly.
func TestSearchCodeModeSDK_IntegrationsDiscovery(t *testing.T) {
	t.Parallel()

	hits := language.SearchCodeModeSDK("flowsk.integrations")
	hitNames := make(map[string]bool, len(hits))
	for _, h := range hits {
		hitNames[h.Name] = true
	}
	for _, want := range []string{
		"flowsk.integrations.status",
		"flowsk.integrations.sync",
	} {
		if !hitNames[want] {
			t.Errorf("SearchCodeModeSDK(\"flowsk.integrations\") missing %q", want)
		}
	}

	syncHits := language.SearchCodeModeSDK("flowsk.integrations.sync")
	if len(syncHits) != 1 || syncHits[0].Name != "flowsk.integrations.sync" {
		t.Fatalf("SearchCodeModeSDK(\"flowsk.integrations.sync\") = %+v, want [flowsk.integrations.sync]", syncHits)
	}

	driftHits := language.SearchCodeModeSDK("drift")
	foundDriftSync := false
	for _, h := range driftHits {
		if h.Name == "flowsk.integrations.sync" {
			foundDriftSync = true
			break
		}
	}
	if !foundDriftSync {
		t.Fatalf("expected flowsk.integrations.sync in SearchCodeModeSDK(\"drift\"), got %+v", driftHits)
	}

	ackHits := language.SearchCodeModeSDK("acknowledgeExternalDrift")
	ackNames := make(map[string]bool, len(ackHits))
	for _, h := range ackHits {
		ackNames[h.Name] = true
	}
	for _, want := range []string{"flowsk.tasks.upsertExternal", "flowsk.tasks.update"} {
		if !ackNames[want] {
			t.Errorf("SearchCodeModeSDK(\"acknowledgeExternalDrift\") missing %q", want)
		}
	}
}

func TestSearchCodeModeSDK_WebhooksCRUDDiscovery(t *testing.T) {
	t.Parallel()

	hits := language.SearchCodeModeSDK("flowsk.webhooks")
	hitNames := make(map[string]bool, len(hits))
	for _, h := range hits {
		hitNames[h.Name] = true
	}
	for _, want := range []string{
		"flowsk.webhooks.events",
		"flowsk.webhooks.config",
		"flowsk.webhooks.list",
		"flowsk.webhooks.get",
		"flowsk.webhooks.create",
		"flowsk.webhooks.update",
		"flowsk.webhooks.delete",
		"flowsk.webhooks.deliveries",
	} {
		if !hitNames[want] {
			t.Errorf("SearchCodeModeSDK(\"flowsk.webhooks\") missing %q", want)
		}
	}
}
