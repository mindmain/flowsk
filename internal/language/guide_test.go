// File guide_test.go verifies offline availability and defensive copying of the
// embedded Cloudflare Code Mode JavaScript SDK specification and workflow examples.
package language_test

import (
	"context"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/language"
)

// TestStaticGuideProvider verifies that the embedded Flowsk Code Mode JavaScript
// SDK specification and defensive example copies are available offline.
func TestStaticGuideProvider(t *testing.T) {
	t.Parallel()

	provider := language.NewGuideProvider()

	spec, err := provider.MarkdownSpec(context.Background())
	if err != nil {
		t.Fatalf("unexpected error fetching MarkdownSpec: %v", err)
	}
	if !strings.Contains(spec, "Cloudflare Code Mode") || !strings.Contains(spec, "declare const flowsk") {
		t.Fatalf("expected MarkdownSpec to contain Cloudflare Code Mode TypeScript SDK declaration")
	}
	for _, want := range []string{
		"questions: {",
		"ask(in:",
		"search(query: string, opts?:",
		"linkTask(idOrKey: string, taskOrTasks: string | string[]): Question;",
		"unlinkTask(idOrKey: string, taskOrTasks: string | string[]): Question;",
		"answer(idOrKey: string, answer: string | { selected?: string | string[]; selectedOptionIds?: string[]; answer?: string; note?: string }): Question;",
		"submit(idOrKey: string, note?: string): Question;",
		"reopen(idOrKey: string, note?: string): Question;",
		"submittedAt",
		"submittedNote",
		"externalReplies",
		"externalCommentId",
		"externalLastSyncedAt",
		"dismiss(idOrKey: string, reason?: string): Question;",
		"includeQuestions?: boolean",
		"flowsk.questions.ask",
		"flowsk.questions.search",
		"flowsk.questions.linkTask",
		"single_select",
		"multi_select",
		"snapshots: {",
		"verify(snapshotId: string): SnapshotVerification;",
		"restore(snapshotId: string): SnapshotRestore;",
		"prune(keepLatest?: number):",
		"integrations: {",
		`status(opts?: { provider?: "clickup"; project?: string }):`,
		`sync(opts?: { provider?: "clickup"; project?: string; bindingId?: string; dryRun?: boolean }):`,
		"flowsk.integrations.sync",
		"externalProvider",
		"externalUrl",
		"externalStatus",
		"externalUpdatedAt",
		"lastSyncedAt",
		"externalUpstreamDrifted",
		"acknowledgeExternalDrift",
		"branch(): string",
		"branch:<name>",
		"is:unbranched",
		"allBranches?: boolean",
	} {
		if !strings.Contains(spec, want) {
			t.Fatalf("expected MarkdownSpec to contain %q", want)
		}
		if !strings.Contains(language.DefaultLanguageGuideMarkdown, want) {
			t.Fatalf("expected DefaultLanguageGuideMarkdown to contain %q", want)
		}
	}

	examples1, err := provider.Examples(context.Background())
	if err != nil {
		t.Fatalf("unexpected error fetching Examples: %v", err)
	}
	if len(examples1) == 0 {
		t.Fatalf("expected at least one built-in Code Mode JavaScript example")
	}
	if pb := examples1[0].ToProto(); pb.GetSlug() == "" || !strings.Contains(pb.GetScript(), "flowsk.") {
		t.Fatalf("expected valid JavaScript example proto conversion, got %+v", pb)
	}
	foundQuestionsExample := false
	for _, ex := range examples1 {
		if ex.Slug == "clarification-questions-lifecycle" && strings.Contains(ex.Script, "flowsk.questions.ask") {
			foundQuestionsExample = true
			break
		}
	}
	if !foundQuestionsExample {
		t.Fatalf("expected clarification-questions-lifecycle example in GuideProvider.Examples")
	}

	// Verify defensive slice copy across calls.
	origSlug := examples1[0].Slug
	examples1[0].Slug = "mutated-slug"

	examples2, err := provider.Examples(context.Background())
	if err != nil {
		t.Fatalf("unexpected error fetching Examples second time: %v", err)
	}
	if examples2[0].Slug != origSlug {
		t.Fatalf("expected defensive copy, got mutated slug %q", examples2[0].Slug)
	}
}

// TestExtractGuideSection verifies clean extraction of overview, syntax, verbs,
// filters, and examples sections from the language guide Markdown.
func TestExtractGuideSection(t *testing.T) {
	t.Parallel()

	provider := language.NewGuideProvider()
	ctx := context.Background()

	sections := map[string]string{
		"overview": "Core Guarantees",
		"filters":  "Search Qualifiers",
		"syntax":   "questions: {",
		"verbs":    "upsertExternal",
		"examples": "flowsk.questions.answer",
	}
	for sec, wantToken := range sections {
		got := language.ExtractGuideSection(language.DefaultLanguageGuideMarkdown, sec)
		if !strings.Contains(got, wantToken) {
			t.Fatalf("ExtractGuideSection(%q) missing expected token %q; got:\n%s", sec, wantToken, got)
		}
		if sec == "filters" && strings.Contains(got, "Multi-Step Atomic JavaScript Recipes") {
			t.Fatalf("ExtractGuideSection(%q) leaked unrelated examples section:\n%s", sec, got)
		}
		fromProvider, err := provider.SectionMarkdown(ctx, sec)
		if err != nil || fromProvider != got {
			t.Fatalf("SectionMarkdown(%q) mismatch: err=%v", sec, err)
		}
	}
}
