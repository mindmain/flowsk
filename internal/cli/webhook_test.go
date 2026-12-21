// File webhook_test.go verifies `flowsk webhook` subcommand validation, flag
// isolation, and nil-dependency safety without mutating global CLI state.
package cli_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/cli"
)

func TestWebhookCLI_ValidationBeforeDependencies(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "create missing url",
			args:    []string{"webhook", "create", "--events", "plan.completed"},
			wantErr: "--url is required",
		},
		{
			name:    "create missing events",
			args:    []string{"webhook", "create", "--url", "https://example.com/hook"},
			wantErr: "--events is required",
		},
		{
			name:    "update invalid uuid",
			args:    []string{"webhook", "update", "not-a-uuid", "--name", "x"},
			wantErr: "expected UUID",
		},
		{
			name:    "update conflicting enabled/disabled",
			args:    []string{"webhook", "update", "00000000-0000-0000-0000-000000000001", "--enabled", "--disabled"},
			wantErr: "cannot specify both",
		},
		{
			name:    "delete invalid uuid",
			args:    []string{"webhook", "delete", "bad-id"},
			wantErr: "expected UUID",
		},
		{
			name:    "test invalid uuid",
			args:    []string{"webhook", "test", "bad-id"},
			wantErr: "expected UUID",
		},
		{
			name:    "deliveries invalid limit",
			args:    []string{"webhook", "deliveries", "--limit", "500"},
			wantErr: "--limit must be between 1 and 100",
		},
		{
			name:    "retry invalid uuid",
			args:    []string{"webhook", "retry", "bad-id"},
			wantErr: "expected UUID",
		},
		{
			name:    "goal plan-complete blank arg",
			args:    []string{"goal", "plan-complete", "   "},
			wantErr: "must not be empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			root := cli.NewRootCommand(cli.DefaultDependencies())
			root.SetOut(&out)
			root.SetErr(&errBuf)
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("args=%v: expected error containing %q, got %v", tc.args, tc.wantErr, err)
			}
		})
	}
}

func TestWebhookCLI_RenderFormats(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	cfg := cli.WebhookConfigView{
		ProjectID:    "11111111-1111-1111-1111-111111111111",
		WorkspaceID:  "22222222-2222-2222-2222-222222222222",
		SigningToken: "flw_whsec_visible_test_token_1234",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	events := []cli.WebhookEventView{
		{
			EventType:   "plan.completed",
			Category:    "automation",
			Label:       "Plan Completed",
			Description: "Goal plan marked ready.",
			Featured:    true,
		},
	}
	webhooks := []cli.WebhookView{
		{
			ID:                 "33333333-3333-3333-3333-333333333333",
			ProjectID:          cfg.ProjectID,
			Name:               "Automation",
			TargetURL:          "https://hooks.internal/flowsk",
			Events:             []string{"plan.completed", "question.all_answered"},
			Enabled:            true,
			LastDeliveryStatus: "ok",
			LastHTTPStatus:     200,
			CreatedAt:          now,
			UpdatedAt:          now,
		},
	}
	deliveries := []cli.WebhookDeliveryView{
		{
			ID:           "44444444-4444-4444-4444-444444444444",
			WebhookID:    webhooks[0].ID,
			EventType:    "question.all_answered",
			Status:       "succeeded",
			AttemptCount: 1,
			MaxAttempts:  4,
			HTTPStatus:   204,
			DurationMS:   18,
			CreatedAt:    now,
		},
	}
	testRes := cli.WebhookTestResultView{
		Delivery: deliveries[0],
		Webhook:  webhooks[0],
	}

	for _, format := range []cli.OutputFormat{cli.FormatHuman, cli.FormatCompact, cli.FormatTSV, cli.FormatJSON} {
		var buf bytes.Buffer
		if err := cli.Render(&buf, format, 0, cfg); err != nil {
			t.Fatalf("render cfg %s: %v", format, err)
		}
		if !strings.Contains(buf.String(), cfg.SigningToken) {
			t.Fatalf("format %s hid signing token: %s", format, buf.String())
		}

		for name, payload := range map[string]any{
			"events":     events,
			"webhooks":   webhooks,
			"deliveries": deliveries,
			"test":       testRes,
		} {
			buf.Reset()
			if err := cli.Render(&buf, format, 0, payload); err != nil {
				t.Fatalf("render %s %s: %v", name, format, err)
			}
			if buf.Len() == 0 {
				t.Fatalf("empty render for %s %s", name, format)
			}
		}
	}
}
