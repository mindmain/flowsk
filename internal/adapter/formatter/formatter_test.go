// Package formatter_test verifies all OutputFormatter methods across all
// supported terminal and agent encodings (human, compact, tsv, jsonl, json,
// markdown, md), including visual goal progress bars, priority/status/blocker/lease
// badges, QuestionView / QuestionListResult formatting, and strict line-safe
// MaxTokens budget truncation with "+N more omitted" continuation trailers.
package formatter_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mindmain/flowsk/internal/adapter/formatter"
	"github.com/mindmain/flowsk/internal/domain/audit"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

type sampleFixtures struct {
	workspaces   []workspace.Workspace
	proj         project.Project
	projects     []project.Project
	objProg      formatter.ObjectiveProgress
	objectives   []formatter.ObjectiveProgress
	fullTask     task.Task
	queue        []task.CompactTaskSummary
	question     formatter.QuestionView
	questions    []formatter.QuestionView
	questionList formatter.QuestionListResult
	digest       task.ProjectDigest
	board        formatter.BoardView
	audits       []audit.Record
}

func buildFixtures() sampleFixtures {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	target := now.Add(14 * 24 * time.Hour)
	leaseExp := now.Add(30 * time.Minute)

	wsID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	projID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	objID := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	taskID := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	actorID := uuid.MustParse("55555555-5555-5555-5555-555555555555")

	ws := workspace.Workspace{
		ID:                     wsID,
		Slug:                   "acme-eng",
		Name:                   "Acme Engineering",
		Description:            "Core platform workspace",
		DefaultLeaseTTLSeconds: 900,
		Labels:                 map[string]string{"tier": "prod"},
		CreatedAt:              now,
		UpdatedAt:              now,
	}

	proj := project.Project{
		ID:            projID,
		WorkspaceID:   wsID,
		Slug:          "flowsk-core",
		KeyPrefix:     "FLW",
		Name:          "Flowsk Core Engine",
		Description:   "Local-first and ConnectRPC multi-agent coordination engine",
		RemoteRepoURL: "https://github.com/mindmain/flowsk",
		DefaultBranch: "main",
		Status:        project.StatusActive,
		Tags:          []string{"golang", "sqlite"},
		TaskSeq:       110,
		CreatedBy:     actorID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	obj := objective.Objective{
		ID:              objID,
		WorkspaceID:     wsID,
		ProjectID:       projID,
		Slug:            "v1-terminal-ux",
		Title:           "Deliver first-class terminal UX and compact agent protocol",
		Summary:         "Ensure human boards and agent queues coexist cleanly.",
		SuccessCriteria: []string{"Progress bars render in TTY", "Compact format stays ultra-low-token"},
		Status:          objective.StatusActive,
		PriorityRank:    1,
		TargetDate:      &target,
		CreatedBy:       actorID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	objProg := formatter.ObjectiveProgress{
		Objective:      obj,
		TotalTasks:     8,
		CompletedTasks: 3,
		BlockedTasks:   1,
	}

	fullTask := task.Task{
		ID:                 taskID,
		WorkspaceID:        wsID,
		ProjectID:          projID,
		ObjectiveID:        &objID,
		Key:                "FLW-104",
		Kind:               task.KindFeature,
		Title:              "Add ClaimLease fencing and terminal board renderer",
		Description:        "Implement optimistic lease checks and terminal Kanban formatting with zero repo pollution.",
		AcceptanceCriteria: []string{"Enforce lease token on renewal", "Render [URGENT] and @agent-1 badges"},
		Status:             task.StatusBlocked,
		Priority:           task.PriorityCritical,
		Tags:               []string{"golang", "tx"},
		Labels:             map[string]string{"area": "adapter"},
		ActiveLease: &task.ClaimLease{
			TaskID:        taskID,
			WorkspaceID:   wsID,
			LeaseToken:    "lease-tok-01",
			HolderActorID: actorID,
			HolderKind:    authctx.ActorKindAgent,
			HolderHandle:  "agent-1",
			AcquiredAt:    now,
			HeartbeatAt:   now,
			ExpiresAt:     leaseExp,
		},
		UnresolvedBlockerCount: 2,
		Version:                3,
		CreatedBy:              actorID,
		CreatedAt:              now,
		UpdatedAt:              now,
	}

	readyItem := task.CompactTaskSummary{
		ID:            uuid.New(),
		Key:           "FLW-105",
		Kind:          task.KindFeature,
		Title:         "Wire ConnectRPC client headers",
		Status:        task.StatusReady,
		Priority:      task.PriorityCritical,
		ObjectiveSlug: "v1-terminal-ux",
		Tags:          []string{"rpc", "client"},
		UpdatedAt:     now,
	}
	leasedItem := task.CompactTaskSummary{
		ID:             taskID,
		Key:            "FLW-104",
		Kind:           task.KindFeature,
		Title:          "Add ClaimLease fencing",
		Status:         task.StatusInProgress,
		Priority:       task.PriorityHigh,
		ObjectiveSlug:  "v1-terminal-ux",
		HolderHandle:   "agent-1",
		LeaseExpiresAt: &leaseExp,
		Tags:           []string{"golang", "tx"},
		UpdatedAt:      now,
	}
	blockedItem := task.CompactTaskSummary{
		ID:                     uuid.New(),
		Key:                    "FLW-106",
		Kind:                   task.KindBug,
		Title:                  "Unblock downstream migration gate",
		Status:                 task.StatusBlocked,
		Priority:               task.PriorityCritical,
		UnresolvedBlockerCount: 1,
		Tags:                   []string{"db"},
		UpdatedAt:              now,
	}

	digest := task.ProjectDigest{
		WorkspaceID:      wsID,
		ProjectID:        projID,
		ProjectSlug:      proj.Slug,
		ProjectKeyPrefix: proj.KeyPrefix,
		GeneratedAt:      now,
		CountsByStatus: map[task.Status]int32{
			task.StatusReady:      4,
			task.StatusInProgress: 2,
			task.StatusBlocked:    1,
			task.StatusDone:       3,
		},
		ActiveObjectives: []task.ObjectiveDigestItem{
			{
				ID:            objID,
				Slug:          obj.Slug,
				Title:         obj.Title,
				PriorityRank:  1,
				OpenTaskCount: 5,
				DoneTaskCount: 3,
			},
		},
		ReadyQueue:   []task.CompactTaskSummary{readyItem},
		ActiveLeases: []task.CompactTaskSummary{leasedItem},
		BlockedTasks: []task.CompactTaskSummary{blockedItem},
	}

	board := formatter.BoardView{
		Project:    proj,
		Objectives: []formatter.ObjectiveProgress{objProg},
		Digest:     digest,
	}

	audits := []audit.Record{
		{
			ID:           uuid.New(),
			WorkspaceID:  wsID,
			ActorID:      actorID,
			ActorKind:    authctx.ActorKindAgent,
			ActorHandle:  "agent-1",
			Action:       tx.AuditActionClaim,
			ResourceType: "task",
			ResourceID:   "FLW-104",
			NewValues:    []byte(`{"status":"in_progress","holder":"agent-1"}`),
			OccurredAt:   now,
		},
	}

	resolverID := uuid.MustParse("66666666-6666-6666-6666-666666666666")
	answeredAt := now.Add(15 * time.Minute)
	openQ := formatter.QuestionView{
		Question: question.Question{
			ID:             uuid.MustParse("77777777-7777-7777-7777-777777777771"),
			WorkspaceID:    wsID,
			ProjectID:      projID,
			ObjectiveID:    &objID,
			TaskID:         &taskID,
			SequenceNumber: 1,
			Identifier:     "FLW-Q1",
			Title:          "Should QuestionService support batch answer operations?",
			Context:        "Need clarity on whether CLI and MCP require atomic multi-question answers.",
			Status:         question.StatusAnswered,
			PriorityRank:   1,
			Answer:         "Keep AnswerQuestion single-item per RPC; batch via Code Mode transactions.",
			AskedByActorID: actorID,
			AnsweredByActorID: func() *uuid.UUID {
				return &resolverID
			}(),
			AnsweredAt: &answeredAt,
			CreatedAt:  now,
			UpdatedAt:  answeredAt,
		},
		ProjectKey:       proj.KeyPrefix,
		ObjectiveSlug:    obj.Slug,
		TaskKey:          fullTask.Key,
		AskedByHandle:    "agent-1",
		AnsweredByHandle: "mario",
	}
	secondQ := formatter.QuestionView{
		Question: question.Question{
			ID:             uuid.MustParse("77777777-7777-7777-7777-777777777772"),
			WorkspaceID:    wsID,
			ProjectID:      projID,
			SequenceNumber: 2,
			Identifier:     "FLW-Q2",
			Title:          "Which retry jitter strategy should remote Connect clients use?",
			Status:         question.StatusOpen,
			PriorityRank:   2,
			AskedByActorID: actorID,
			CreatedAt:      now,
			UpdatedAt:      now,
		},
		ProjectKey:    proj.KeyPrefix,
		AskedByHandle: "agent-1",
	}
	questions := []formatter.QuestionView{openQ, secondQ}

	return sampleFixtures{
		workspaces:   []workspace.Workspace{ws},
		proj:         proj,
		projects:     []project.Project{proj},
		objProg:      objProg,
		objectives:   []formatter.ObjectiveProgress{objProg},
		fullTask:     fullTask,
		queue:        []task.CompactTaskSummary{readyItem, leasedItem, blockedItem},
		question:     openQ,
		questions:    questions,
		questionList: formatter.QuestionListResult{Items: questions, NextCursor: "cursor-page-2"},
		digest:       digest,
		board:        board,
		audits:       audits,
	}
}

// TestOutputFormatter_AllMethodsAcrossAllFormats verifies every OutputFormatter
// method across human, compact, tsv, jsonl, json, markdown, and md encodings.
func TestOutputFormatter_AllMethodsAcrossAllFormats(t *testing.T) {
	t.Parallel()

	fx := buildFixtures()
	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()

	formats := []formatter.Format{
		formatter.FormatHuman,
		formatter.FormatCompact,
		formatter.FormatTSV,
		formatter.FormatJSONL,
		formatter.FormatJSON,
		formatter.FormatMarkdown,
		formatter.FormatMarkdownShort,
	}

	type methodCase struct {
		name string
		call func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error
	}

	methods := []methodCase{
		{
			name: "FormatWorkspaces",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatWorkspaces(ctx, w, fx.workspaces, opts)
			},
		},
		{
			name: "FormatProject",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatProject(ctx, w, fx.proj, opts)
			},
		},
		{
			name: "FormatProjects",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatProjects(ctx, w, fx.projects, opts)
			},
		},
		{
			name: "FormatObjective",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatObjective(ctx, w, fx.objProg, opts)
			},
		},
		{
			name: "FormatObjectives",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatObjectives(ctx, w, fx.objectives, opts)
			},
		},
		{
			name: "FormatTask",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatTask(ctx, w, fx.fullTask, opts)
			},
		},
		{
			name: "FormatTaskQueue",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatTaskQueue(ctx, w, fx.queue, opts)
			},
		},
		{
			name: "FormatQuestion",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatQuestion(ctx, w, fx.question, opts)
			},
		},
		{
			name: "FormatQuestions",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatQuestions(ctx, w, fx.questions, opts)
			},
		},
		{
			name: "FormatQuestionList",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatQuestionList(ctx, w, fx.questionList, opts)
			},
		},
		{
			name: "FormatProjectDigest",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatProjectDigest(ctx, w, fx.digest, opts)
			},
		},
		{
			name: "FormatBoard",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatBoard(ctx, w, fx.board, opts)
			},
		},
		{
			name: "FormatAuditRecords",
			call: func(w *bytes.Buffer, opts formatter.TokenBudgetOptions) error {
				return outFmt.FormatAuditRecords(ctx, w, fx.audits, opts)
			},
		},
	}

	for _, mc := range methods {
		for _, f := range formats {
			t.Run(mc.name+"_"+string(f), func(t *testing.T) {
				t.Parallel()
				var buf bytes.Buffer
				err := mc.call(&buf, formatter.TokenBudgetOptions{
					Format:    f,
					OmitUUIDs: true,
				})
				if err != nil {
					t.Fatalf("%s(%s) returned unexpected error: %v", mc.name, f, err)
				}
				rendered := buf.String()
				if strings.TrimSpace(rendered) == "" {
					t.Fatalf("%s(%s) produced empty output", mc.name, f)
				}

				switch f {
				case formatter.FormatJSON:
					var parsed any
					if jsonErr := json.Unmarshal(buf.Bytes(), &parsed); jsonErr != nil {
						t.Fatalf("%s(json) emitted invalid JSON: %v\n%s", mc.name, jsonErr, rendered)
					}
				case formatter.FormatJSONL:
					lines := strings.Split(strings.TrimSpace(rendered), "\n")
					for i, line := range lines {
						var parsed map[string]any
						if jsonErr := json.Unmarshal([]byte(line), &parsed); jsonErr != nil {
							t.Fatalf("%s(jsonl) line %d invalid JSON: %v\n%s", mc.name, i, jsonErr, line)
						}
					}
				case formatter.FormatTSV:
					if !strings.Contains(rendered, "\t") {
						t.Fatalf("%s(tsv) expected tab-separated columns, got:\n%s", mc.name, rendered)
					}
				case formatter.FormatMarkdown, formatter.FormatMarkdownShort:
					if !strings.Contains(rendered, "#") && !strings.Contains(rendered, "|") {
						t.Fatalf("%s(%s) expected GFM headings or tables, got:\n%s", mc.name, f, rendered)
					}
				}
			})
		}
	}
}

// TestOutputFormatter_HumanTerminalUXBadgesAndProgressBars verifies that FormatHuman
// renders visual goal completion progress bars ("3/8 [...] 37%"), priority badges
// ("[URGENT]"), blocker badges ("[BLOCKED]"), and lease holder handles ("@agent-1").
func TestOutputFormatter_HumanTerminalUXBadgesAndProgressBars(t *testing.T) {
	t.Parallel()

	fx := buildFixtures()
	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()

	var boardBuf bytes.Buffer
	if err := outFmt.FormatBoard(ctx, &boardBuf, fx.board, formatter.TokenBudgetOptions{
		Format:        formatter.FormatHuman,
		TerminalWidth: 110,
	}); err != nil {
		t.Fatalf("FormatBoard(human) failed: %v", err)
	}
	boardText := boardBuf.String()

	requiredBoardTokens := []string{
		"Flowsk Core Engine",
		"FLW",
		"3/8",
		"37%",
		"█",
		"░",
		"[URGENT]",
		"[BLOCKED]",
		"@agent-1",
		"FLW-104",
		"FLW-105",
		"FLW-106",
	}
	for _, tok := range requiredBoardTokens {
		if !strings.Contains(boardText, tok) {
			t.Fatalf("FormatBoard(human) missing expected terminal UX token %q in:\n%s", tok, boardText)
		}
	}

	var taskBuf bytes.Buffer
	if err := outFmt.FormatTask(ctx, &taskBuf, fx.fullTask, formatter.TokenBudgetOptions{
		Format:            formatter.FormatHuman,
		TruncateBodyChars: 40,
	}); err != nil {
		t.Fatalf("FormatTask(human) failed: %v", err)
	}
	taskText := taskBuf.String()
	for _, tok := range []string{"FLW-104", "[URGENT]", "[BLOCKED]", "@agent-1"} {
		if !strings.Contains(taskText, tok) {
			t.Fatalf("FormatTask(human) missing token %q in:\n%s", tok, taskText)
		}
	}
}

// TestOutputFormatter_MaxTokensNeverCutsMidLineAndAppendsOmittedTrailer verifies
// that when MaxTokens > 0, excess items are elided cleanly at whole-line boundaries
// and an explicit "+N more omitted" trailer is appended.
func TestOutputFormatter_MaxTokensNeverCutsMidLineAndAppendsOmittedTrailer(t *testing.T) {
	t.Parallel()

	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()

	const totalTasks = 12
	items := make([]task.CompactTaskSummary, 0, totalTasks)
	for i := 1; i <= totalTasks; i++ {
		items = append(items, task.CompactTaskSummary{
			ID:       uuid.New(),
			Key:      fmt.Sprintf("FLW-%03d", i),
			Kind:     task.KindFeature,
			Title:    fmt.Sprintf("Implement deterministic subsystem task number %02d for verification", i),
			Status:   task.StatusReady,
			Priority: task.PriorityHigh,
			Tags:     []string{"golang", "tdd"},
		})
	}

	for _, f := range []formatter.Format{
		formatter.FormatCompact,
		formatter.FormatHuman,
		formatter.FormatTSV,
		formatter.FormatJSONL,
		formatter.FormatMarkdown,
	} {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			err := outFmt.FormatTaskQueue(ctx, &buf, items, formatter.TokenBudgetOptions{
				Format:    f,
				MaxTokens: 80, // ~320 bytes: fits a few items + trailer, never all 12.
				OmitUUIDs: true,
			})
			if err != nil {
				t.Fatalf("FormatTaskQueue(%s) with MaxTokens failed: %v", f, err)
			}

			out := buf.String()
			if !strings.HasSuffix(out, "\n") {
				t.Fatalf("expected newline-terminated output (never cut mid-line), got:\n%q", out)
			}
			if !strings.Contains(out, "more omitted") || !strings.Contains(out, "+") {
				t.Fatalf("expected explicit '+N more omitted' trailer in %s output, got:\n%s", f, out)
			}
			if strings.Contains(out, "FLW-012") {
				t.Fatalf("expected tail item FLW-012 to be elided under tight MaxTokens budget, got:\n%s", out)
			}

			// Verify no included FLW-xxx line was chopped mid-title.
			for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
				if strings.Contains(line, "FLW-") && !strings.Contains(line, "verification") {
					t.Fatalf("line appears cut mid-line in %s output: %q", f, line)
				}
			}
		})
	}
}

// TestOutputFormatter_ValidationAndCanceledContext verifies invalid Format
// rejection and context cancellation handling.
func TestOutputFormatter_ValidationAndCanceledContext(t *testing.T) {
	t.Parallel()

	outFmt := formatter.NewOutputFormatter()
	var buf bytes.Buffer

	err := outFmt.FormatWorkspaces(context.Background(), &buf, nil, formatter.TokenBudgetOptions{
		Format: formatter.Format("xml-unsupported"),
	})
	if !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for unsupported format, got %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := outFmt.FormatWorkspaces(canceledCtx, &buf, nil, formatter.TokenBudgetOptions{Format: formatter.FormatCompact}); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

// TestOutputFormatter_ExternalIDMarkdownDocAndEmptyJSONL verifies that external_id
// and has_markdown_doc render across JSON, JSONL, Compact, TSV, Human, and Markdown,
// and that empty JSONL slices emit an empty string instead of "{}\n".
func TestOutputFormatter_ExternalIDMarkdownDocAndEmptyJSONL(t *testing.T) {
	t.Parallel()

	fx := buildFixtures()
	fx.proj.HasMarkdownDoc = true
	fx.fullTask.ExternalID = "CU-869abc"
	fx.fullTask.HasMarkdownDoc = true
	fx.queue[0].ExternalID = "CU-869abc"
	fx.queue[0].HasMarkdownDoc = true

	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()

	// 1. Empty JSONL must emit "" (0 bytes), never "{}\n".
	var emptyBuf bytes.Buffer
	if err := outFmt.FormatTaskQueue(ctx, &emptyBuf, nil, formatter.TokenBudgetOptions{Format: formatter.FormatJSONL}); err != nil {
		t.Fatalf("FormatTaskQueue(empty jsonl): %v", err)
	}
	if emptyBuf.String() != "" {
		t.Fatalf("expected empty JSONL output \"\", got %q", emptyBuf.String())
	}

	// 2. Verify external_id & has_markdown_doc across all formats for FormatTask & FormatTaskQueue & FormatProject.
	for _, f := range []formatter.Format{
		formatter.FormatJSON,
		formatter.FormatJSONL,
		formatter.FormatCompact,
		formatter.FormatTSV,
		formatter.FormatHuman,
		formatter.FormatMarkdown,
	} {
		var taskBuf, queueBuf, projBuf bytes.Buffer
		if err := outFmt.FormatTask(ctx, &taskBuf, fx.fullTask, formatter.TokenBudgetOptions{Format: f, OmitUUIDs: true}); err != nil {
			t.Fatalf("FormatTask(%s): %v", f, err)
		}
		if err := outFmt.FormatTaskQueue(ctx, &queueBuf, fx.queue[:1], formatter.TokenBudgetOptions{Format: f, OmitUUIDs: true}); err != nil {
			t.Fatalf("FormatTaskQueue(%s): %v", f, err)
		}
		if err := outFmt.FormatProject(ctx, &projBuf, fx.proj, formatter.TokenBudgetOptions{Format: f, OmitUUIDs: true}); err != nil {
			t.Fatalf("FormatProject(%s): %v", f, err)
		}
		for label, rendered := range map[string]string{"task": taskBuf.String(), "queue": queueBuf.String()} {
			if !strings.Contains(rendered, "CU-869abc") {
				t.Fatalf("%s(%s) missing ExternalID CU-869abc:\n%s", label, f, rendered)
			}
			lower := strings.ToLower(rendered)
			if !strings.Contains(lower, "md") && !strings.Contains(lower, "has_markdown_doc") && !strings.Contains(lower, "true") {
				t.Fatalf("%s(%s) missing markdown doc indicator:\n%s", label, f, rendered)
			}
		}
		projLower := strings.ToLower(projBuf.String())
		if f == formatter.FormatJSON || f == formatter.FormatJSONL {
			if !strings.Contains(projLower, `"has_markdown_doc": true`) && !strings.Contains(projLower, `"has_markdown_doc":true`) {
				t.Fatalf("FormatProject(%s) missing has_markdown_doc:\n%s", f, projBuf.String())
			}
		}
	}
}

// TestOutputFormatter_QuestionDetailsTruncationOmitUUIDsAndEmptyLists verifies
// QuestionView / QuestionListResult rendering across all formats, TruncateBodyChars,
// OmitUUIDs, NextCursor preservation in JSON, and empty list handling.
func TestOutputFormatter_QuestionDetailsTruncationOmitUUIDsAndEmptyLists(t *testing.T) {
	t.Parallel()

	fx := buildFixtures()
	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()

	// Empty Question slice / QuestionListResult JSONL must emit "" (0 bytes).
	var emptyJSONL bytes.Buffer
	if err := outFmt.FormatQuestionList(ctx, &emptyJSONL, formatter.QuestionListResult{}, formatter.TokenBudgetOptions{
		Format: formatter.FormatJSONL,
	}); err != nil {
		t.Fatalf("FormatQuestionList(empty jsonl): %v", err)
	}
	if emptyJSONL.String() != "" {
		t.Fatalf("expected empty JSONL output \"\", got %q", emptyJSONL.String())
	}

	// Empty fallback messages across human, compact, and markdown.
	for format, want := range map[formatter.Format]string{
		formatter.FormatHuman:    "(no questions)",
		formatter.FormatCompact:  "questions none",
		formatter.FormatMarkdown: "_No questions._",
	} {
		var buf bytes.Buffer
		if err := outFmt.FormatQuestions(ctx, &buf, nil, formatter.TokenBudgetOptions{Format: format}); err != nil {
			t.Fatalf("FormatQuestions(empty %s): %v", format, err)
		}
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("FormatQuestions(empty %s) expected %q, got %q", format, want, buf.String())
		}
	}

	// Single QuestionView across human, compact, markdown, json with TruncateBodyChars & OmitUUIDs.
	qUUID := fx.question.Question.ID.String()
	for _, f := range []formatter.Format{
		formatter.FormatHuman,
		formatter.FormatCompact,
		formatter.FormatTSV,
		formatter.FormatJSONL,
		formatter.FormatJSON,
		formatter.FormatMarkdown,
	} {
		var buf bytes.Buffer
		err := outFmt.FormatQuestion(ctx, &buf, fx.question, formatter.TokenBudgetOptions{
			Format:            f,
			TruncateBodyChars: 24,
			OmitUUIDs:         true,
		})
		if err != nil {
			t.Fatalf("FormatQuestion(%s): %v", f, err)
		}
		out := buf.String()
		if strings.Contains(out, qUUID) {
			t.Fatalf("FormatQuestion(%s) with OmitUUIDs=true leaked UUID %s:\n%s", f, qUUID, out)
		}
		for _, tok := range []string{"FLW-Q1", "answered", "agent-1", "mario", "FLW-104"} {
			if !strings.Contains(strings.ToLower(out), strings.ToLower(tok)) {
				t.Fatalf("FormatQuestion(%s) missing %q in:\n%s", f, tok, out)
			}
		}
		if !strings.Contains(out, "...") {
			t.Fatalf("FormatQuestion(%s) expected TruncateBodyChars ellipsis in:\n%s", f, out)
		}
	}

	// Verify OmitUUIDs=false includes UUIDs and FormatQuestionList(json) includes next_cursor.
	var listJSON bytes.Buffer
	if err := outFmt.FormatQuestionList(ctx, &listJSON, fx.questionList, formatter.TokenBudgetOptions{
		Format:    formatter.FormatJSON,
		OmitUUIDs: false,
	}); err != nil {
		t.Fatalf("FormatQuestionList(json): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(listJSON.Bytes(), &decoded); err != nil {
		t.Fatalf("FormatQuestionList(json) invalid JSON: %v\n%s", err, listJSON.String())
	}
	if decoded["next_cursor"] != "cursor-page-2" {
		t.Fatalf("expected next_cursor=cursor-page-2, got %v", decoded["next_cursor"])
	}
	if !strings.Contains(listJSON.String(), qUUID) {
		t.Fatalf("expected UUID %s when OmitUUIDs=false", qUUID)
	}
}

// TestOutputFormatter_QuestionMaxTokensElision verifies that FormatQuestions and
// FormatQuestionList respect MaxTokens across all formats without cutting lines
// mid-record and emit explicit omitted trailers.
func TestOutputFormatter_QuestionMaxTokensElision(t *testing.T) {
	t.Parallel()

	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()
	wsID := uuid.New()
	projID := uuid.New()
	actorID := uuid.New()

	const totalQuestions = 12
	items := make([]formatter.QuestionView, 0, totalQuestions)
	for i := 1; i <= totalQuestions; i++ {
		items = append(items, formatter.QuestionView{
			Question: question.Question{
				ID:             uuid.New(),
				WorkspaceID:    wsID,
				ProjectID:      projID,
				SequenceNumber: int64(i),
				Identifier:     fmt.Sprintf("FLW-Q%d", i),
				Title:          fmt.Sprintf("Clarify architecture decision number %02d for verification", i),
				Status:         question.StatusOpen,
				PriorityRank:   2,
				AskedByActorID: actorID,
			},
			ProjectKey:    "FLW",
			AskedByHandle: "agent-1",
		})
	}

	for _, f := range []formatter.Format{
		formatter.FormatCompact,
		formatter.FormatHuman,
		formatter.FormatTSV,
		formatter.FormatJSONL,
		formatter.FormatMarkdown,
	} {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			err := outFmt.FormatQuestions(ctx, &buf, items, formatter.TokenBudgetOptions{
				Format:    f,
				MaxTokens: 80,
				OmitUUIDs: true,
			})
			if err != nil {
				t.Fatalf("FormatQuestions(%s) with MaxTokens failed: %v", f, err)
			}
			out := buf.String()
			if !strings.HasSuffix(out, "\n") {
				t.Fatalf("expected newline-terminated output, got:\n%q", out)
			}
			if !strings.Contains(out, "more omitted") || !strings.Contains(out, "+") {
				t.Fatalf("expected '+N more omitted' trailer in %s output, got:\n%s", f, out)
			}
			if strings.Contains(out, "FLW-Q12") {
				t.Fatalf("expected tail item FLW-Q12 elided under tight MaxTokens budget, got:\n%s", out)
			}
			for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
				if strings.Contains(line, "FLW-Q") && !strings.Contains(line, "verification") {
					t.Fatalf("line appears cut mid-line in %s output: %q", f, line)
				}
			}
		})
	}

	// Verify FormatQuestionList(json) under tight MaxTokens keeps valid JSON envelope with omitted summary.
	var jsonBuf bytes.Buffer
	if err := outFmt.FormatQuestionList(ctx, &jsonBuf, formatter.QuestionListResult{
		Items:      items,
		NextCursor: "cursor-next",
	}, formatter.TokenBudgetOptions{
		Format:    formatter.FormatJSON,
		MaxTokens: 120,
		OmitUUIDs: true,
	}); err != nil {
		t.Fatalf("FormatQuestionList(json) with MaxTokens failed: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &env); err != nil {
		t.Fatalf("FormatQuestionList(json) with MaxTokens emitted invalid JSON: %v\n%s", err, jsonBuf.String())
	}
	if _, ok := env["omitted"]; !ok {
		t.Fatalf("expected omitted field in truncated FormatQuestionList(json) envelope: %v", env)
	}
	if env["next_cursor"] != "cursor-next" {
		t.Fatalf("expected next_cursor preserved in truncated FormatQuestionList(json) envelope: %v", env)
	}
}

// TestOutputFormatter_GitBranchBadgesAndBanners verifies that active branch scope
// banners and entity branch badges/columns render cleanly across human, compact,
// tsv, json, jsonl, and markdown outputs.
func TestOutputFormatter_GitBranchBadgesAndBanners(t *testing.T) {
	t.Parallel()

	const branch = "feat/branch-views"
	fx := buildFixtures()
	fx.objProg.Objective.GitBranch = branch
	fx.objectives[0].Objective.GitBranch = branch
	fx.fullTask.GitBranch = branch
	fx.queue[0].GitBranch = branch
	fx.question.Question.GitBranch = branch
	fx.questions[0].Question.GitBranch = branch
	fx.digest.GitBranch = branch
	fx.digest.ReadyQueue[0].GitBranch = branch
	fx.board.Digest = fx.digest
	fx.board.Objectives = fx.objectives

	outFmt := formatter.NewOutputFormatter()
	ctx := context.Background()

	formats := []formatter.Format{
		formatter.FormatHuman,
		formatter.FormatCompact,
		formatter.FormatTSV,
		formatter.FormatJSONL,
		formatter.FormatJSON,
		formatter.FormatMarkdown,
	}

	for _, f := range formats {
		t.Run(string(f), func(t *testing.T) {
			t.Parallel()
			opts := formatter.TokenBudgetOptions{Format: f, OmitUUIDs: true}
			cases := []struct {
				label string
				call  func(w *bytes.Buffer) error
			}{
				{"objective", func(w *bytes.Buffer) error { return outFmt.FormatObjective(ctx, w, fx.objProg, opts) }},
				{"objectives", func(w *bytes.Buffer) error { return outFmt.FormatObjectives(ctx, w, fx.objectives, opts) }},
				{"task", func(w *bytes.Buffer) error { return outFmt.FormatTask(ctx, w, fx.fullTask, opts) }},
				{"queue", func(w *bytes.Buffer) error { return outFmt.FormatTaskQueue(ctx, w, fx.queue[:1], opts) }},
				{"question", func(w *bytes.Buffer) error { return outFmt.FormatQuestion(ctx, w, fx.question, opts) }},
				{"questions", func(w *bytes.Buffer) error { return outFmt.FormatQuestions(ctx, w, fx.questions[:1], opts) }},
				{"digest", func(w *bytes.Buffer) error { return outFmt.FormatProjectDigest(ctx, w, fx.digest, opts) }},
				{"board", func(w *bytes.Buffer) error { return outFmt.FormatBoard(ctx, w, fx.board, opts) }},
			}
			for _, tc := range cases {
				if f == formatter.FormatTSV && (tc.label == "digest" || tc.label == "board") {
					continue
				}
				var buf bytes.Buffer
				if err := tc.call(&buf); err != nil {
					t.Fatalf("%s(%s) err=%v", tc.label, f, err)
				}
				rendered := buf.String()
				if !strings.Contains(rendered, branch) {
					t.Fatalf("%s(%s) missing git branch %q:\n%s", tc.label, f, branch, rendered)
				}
				if f == formatter.FormatHuman && (tc.label == "digest" || tc.label == "board") {
					if !strings.Contains(rendered, "Branch: "+branch) {
						t.Fatalf("%s(human) missing 'Branch: %s' banner:\n%s", tc.label, branch, rendered)
					}
				}
				if f == formatter.FormatJSON || f == formatter.FormatJSONL {
					if !strings.Contains(rendered, `"git_branch"`) {
						t.Fatalf("%s(%s) missing git_branch field:\n%s", tc.label, f, rendered)
					}
				}
			}
		})
	}
}
