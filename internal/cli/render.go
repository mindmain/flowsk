// File render.go implements the built-in multi-format CLI output encoder
// supporting human terminal tables and goal progress bars (`human`), ultra-low-token
// single-line symbolic records (`compact`), tab-separated streams (`tsv`),
// newline-delimited JSON (`jsonl`), indented JSON (`json`), and GitHub-Flavored
// Markdown (`md`/`markdown`), bounded by optional `--max-tokens` budgets.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"
)

// ResolveOutputFormat resolves FormatAuto into FormatHuman for interactive TTYs
// (and in-memory non-file writers) or FormatCompact for non-TTY OS pipes, and
// normalizes FormatMarkdownFull ("markdown") to FormatMarkdown ("md").
func ResolveOutputFormat(w io.Writer, format OutputFormat) OutputFormat {
	switch format {
	case "", FormatAuto:
		if f, ok := w.(*os.File); ok {
			if info, err := f.Stat(); err == nil {
				if (info.Mode() & os.ModeCharDevice) != 0 {
					return FormatHuman
				}
				return FormatCompact
			}
		}
		return FormatHuman
	case FormatMarkdownFull:
		return FormatMarkdown
	default:
		return format
	}
}

func renderPayload(w io.Writer, formatter OutputFormatter, opts *GlobalOptions, payload any) error {
	format := FormatAuto
	maxTokens := 0
	if opts != nil {
		format = opts.Format
		maxTokens = opts.MaxTokens
	}
	resolved := ResolveOutputFormat(w, format)
	if formatter != nil {
		return formatter.Format(w, resolved, maxTokens, payload)
	}
	return Render(w, resolved, maxTokens, payload)
}

// Render encodes payload to w in the requested OutputFormat, applying a
// deterministic line-level token ceiling (~4 UTF-8 bytes per token) when
// maxTokens > 0.
func Render(w io.Writer, format OutputFormat, maxTokens int, payload any) error {
	return renderAt(w, format, maxTokens, payload, time.Now().UTC())
}

func renderAt(w io.Writer, format OutputFormat, maxTokens int, payload any, now time.Time) error {
	resolved := ResolveOutputFormat(w, format)
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var buf bytes.Buffer
	var err error
	switch resolved {
	case FormatJSON:
		err = renderJSON(&buf, payload)
	case FormatJSONL:
		err = renderJSONL(&buf, payload)
	case FormatTSV:
		err = renderTSV(&buf, payload)
	case FormatCompact:
		err = renderCompactAt(&buf, payload, now)
	case FormatMarkdown:
		err = renderMarkdownAt(&buf, payload, now)
	case FormatHuman:
		err = renderHumanAt(&buf, payload, now)
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
	if err != nil {
		return err
	}

	out := enforceTokenBudget(buf.String(), maxTokens, resolved)
	_, err = io.WriteString(w, out)
	return err
}

func enforceTokenBudget(text string, maxTokens int, format OutputFormat) string {
	if maxTokens <= 0 || format == FormatJSON {
		return text
	}
	maxBytes := maxTokens * 4
	if len(text) <= maxBytes {
		return text
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	var kept []string
	used := 0
	for _, line := range lines {
		need := len(line) + 1
		if len(kept) > 0 && used+need > maxBytes {
			break
		}
		if len(kept) == 0 && need > maxBytes && maxBytes > 16 {
			kept = append(kept, truncateUTF8RunesByBytes(line, maxBytes-3)+"...")
			break
		}
		kept = append(kept, line)
		used += need
	}
	omitted := len(lines) - len(kept)
	if omitted > 0 {
		kept = append(kept, fmt.Sprintf("... (+%d more lines omitted; --max-tokens=%d)", omitted, maxTokens))
	}
	return strings.Join(kept, "\n") + "\n"
}

func truncateUTF8RunesByBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		rLen := utf8.RuneLen(r)
		if rLen < 0 || b.Len()+rLen > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func renderJSON(w io.Writer, payload any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(payload)
}

func renderJSONL(w io.Writer, payload any) error {
	items, ok := extractSliceItems(payload)
	if !ok {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", data)
		return err
	}
	for _, item := range items {
		data, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "%s\n", data); err != nil {
			return err
		}
	}
	return nil
}

func extractSliceItems(payload any) ([]any, bool) {
	switch v := payload.(type) {
	case WorkspaceListResult:
		return toAnySlice(v.Items), true
	case ActorListResult:
		return toAnySlice(v.Items), true
	case ProjectListResult:
		return toAnySlice(v.Items), true
	case ObjectiveListResult:
		return toAnySlice(v.Items), true
	case TaskListResult:
		return toAnySlice(v.Items), true
	case CommentListResult:
		return toAnySlice(v.Items), true
	case QuestionListResult:
		return toAnySlice(v.Items), true
	case AuditEventListResult:
		return toAnySlice(v.Items), true
	case SnapshotListResult:
		return toAnySlice(v.Items), true
	case ConfigProfileListView:
		return toAnySlice(v.Items), true
	case DockerImageListView:
		return toAnySlice(v.Items), true
	case DockerStatusListView:
		return toAnySlice(v.Items), true
	case WorkspaceOverviewView:
		return toAnySlice(flattenProjectSummaries(v.Projects)), true
	case InstallSkillView:
		return toAnySlice(v.Items), true
	case DoctorReportView:
		return toAnySlice(v.Checks), true
	case SearchView:
		if v.Scope == "sdk" {
			return toAnySlice(v.SDKMethods), true
		}
		if v.Scope == "goals" {
			return toAnySlice(v.Goals), true
		}
		return toAnySlice(v.Tasks), true
	case []WebhookEventView:
		return toAnySlice(v), true
	case []WebhookView:
		return toAnySlice(v), true
	case []WebhookDeliveryView:
		return toAnySlice(v), true
	}
	rv := reflect.ValueOf(payload)
	if rv.IsValid() && rv.Kind() == reflect.Slice {
		out := make([]any, rv.Len())
		for i := range rv.Len() {
			out[i] = rv.Index(i).Interface()
		}
		return out, true
	}
	return nil, false
}

func toAnySlice[T any](in []T) []any {
	out := make([]any, len(in))
	for i := range in {
		out[i] = in[i]
	}
	return out
}

func progressPct(completed, total int) int {
	if total <= 0 {
		return 0
	}
	pct := (completed * 100) / total
	if pct > 100 {
		return 100
	}
	return pct
}

func progressBar(completed, total, width int) string {
	pct := progressPct(completed, total)
	filled := (pct * width) / 100
	if filled > width {
		filled = width
	}
	return fmt.Sprintf("[%s%s] %d/%d (%d%%)",
		strings.Repeat("#", filled),
		strings.Repeat("-", width-filled),
		completed, total, pct,
	)
}

func formatPriorityBadge(p int) string {
	return fmt.Sprintf("P%d", p)
}

// formatLeaseRemaining formats the remaining duration until expiresAt relative
// to now as a compact countdown token (e.g., "28m14s", "45s", or "expired").
func formatLeaseRemaining(expiresAt *time.Time, now time.Time) string {
	if expiresAt == nil || expiresAt.IsZero() {
		return ""
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	remaining := expiresAt.Sub(now)
	if remaining <= 0 {
		return "expired"
	}
	if remaining < time.Second {
		return "1s"
	}
	return remaining.Truncate(time.Second).String()
}

func compactTaskLineAt(t TaskSummaryView, now time.Time) string {
	var extras []string
	if t.ExternalID != "" {
		extras = append(extras, "ext="+t.ExternalID)
	}
	if t.ObjectiveKey != "" {
		extras = append(extras, "obj="+t.ObjectiveKey)
	}
	if t.ParentKey != "" {
		extras = append(extras, "parent="+t.ParentKey)
	}
	if t.GitBranch != "" {
		extras = append(extras, "branch="+singleLine(t.GitBranch))
	}
	if t.Holder != "" {
		holderTag := "@" + t.Holder
		if t.LeaseExpiresAt != nil && !t.LeaseExpiresAt.IsZero() {
			if rem := formatLeaseRemaining(t.LeaseExpiresAt, now); rem != "" {
				holderTag += "(" + rem + ")"
			}
		}
		extras = append(extras, holderTag)
	} else if t.Assignee != "" {
		extras = append(extras, "->"+t.Assignee)
	}
	if t.Blocked {
		if len(t.BlockedBy) > 0 {
			extras = append(extras, "blocked_by="+strings.Join(t.BlockedBy, ","))
		} else {
			extras = append(extras, "BLOCKED")
		}
	}
	for _, lb := range t.Labels {
		extras = append(extras, "#"+lb)
	}
	suffix := ""
	if len(extras) > 0 {
		suffix = " " + strings.Join(extras, " ")
	}
	return fmt.Sprintf("%s [%s|%s] %s%s", t.Key, formatPriorityBadge(t.Priority), t.State, t.Title, suffix)
}

func compactQuestionLine(q QuestionView) string {
	key := firstNonEmptyCLI(q.Key, q.ID, "-")
	status := firstNonEmptyCLI(q.Status, "open")
	var extras []string
	if q.ObjectiveKey != "" {
		extras = append(extras, "~"+singleLine(q.ObjectiveKey))
	}
	if len(q.TaskKeys) > 1 {
		extras = append(extras, "tasks="+strings.Join(q.TaskKeys, ","))
	} else if q.TaskKey != "" {
		extras = append(extras, "task="+singleLine(q.TaskKey))
	}
	if q.AnswerMode == "single_select" || q.AnswerMode == "multi_select" {
		extras = append(extras, "mode="+q.AnswerMode)
	}
	if q.GitBranch != "" {
		extras = append(extras, "branch="+singleLine(q.GitBranch))
	}
	if q.AskedBy != "" {
		extras = append(extras, "@"+singleLine(q.AskedBy))
	}
	if q.AnsweredBy != "" {
		extras = append(extras, "ans=@"+singleLine(q.AnsweredBy))
	}
	suffix := ""
	if len(extras) > 0 {
		suffix = " " + strings.Join(extras, " ")
	}
	return fmt.Sprintf("%s [P%d|%s] %s%s", key, q.Priority, status, singleLine(q.Title), suffix)
}

func formatQuestionLink(q QuestionView) string {
	var parts []string
	if strings.TrimSpace(q.ObjectiveKey) != "" {
		parts = append(parts, "~"+strings.TrimSpace(q.ObjectiveKey))
	}
	if len(q.TaskKeys) > 0 {
		parts = append(parts, strings.Join(q.TaskKeys, ","))
	} else if strings.TrimSpace(q.TaskKey) != "" {
		parts = append(parts, strings.TrimSpace(q.TaskKey))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

func renderBlueprintBundleMarkdown(w io.Writer, v BlueprintBundleView) error {
	if strings.TrimSpace(v.Markdown) == "" && len(v.Questions) > 0 {
		var b strings.Builder
		writeCLIBundleQuestionsSections(&b, v.Questions)
		_, err := io.WriteString(w, ensureTrailingNewline(b.String()))
		return err
	}
	_, err := io.WriteString(w, ensureTrailingNewline(v.Markdown))
	return err
}

func compactObjectiveLine(o ObjectiveView) string {
	pct := progressPct(o.CompletedTasks, o.TotalTasks)
	var tail []string
	if o.TargetDate != "" {
		tail = append(tail, "due="+o.TargetDate)
	}
	if o.Owner != "" {
		tail = append(tail, "@"+o.Owner)
	}
	if o.GitBranch != "" {
		tail = append(tail, "branch="+singleLine(o.GitBranch))
	}
	suffix := ""
	if len(tail) > 0 {
		suffix = " " + strings.Join(tail, " ")
	}
	return fmt.Sprintf("%s [%s|%s|%s] %d/%d (%d%%) %s%s",
		o.Key, o.Kind, o.Status, formatPriorityBadge(o.Priority),
		o.CompletedTasks, o.TotalTasks, pct, o.Title, suffix)
}

func renderCompact(w io.Writer, payload any) error {
	return renderCompactAt(w, payload, time.Now().UTC())
}

func renderCompactAt(w io.Writer, payload any, now time.Time) error {
	switch v := payload.(type) {
	case WorkspaceView:
		_, err := fmt.Fprintf(w, "ws %s name=%q ttl=%ds\n", v.Slug, v.Name, v.DefaultLeaseTTLSeconds)
		return err
	case WorkspaceListResult:
		for _, ws := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\n", ws.Slug, ws.Name)
		}
		return nil
	case WorkspaceUseView:
		_, err := fmt.Fprintf(w, "workspace=%s config=%s\n", v.Workspace, v.ConfigFile)
		return err
	case ActorView:
		_, err := fmt.Fprintf(w, "actor %s [%s] role=%s model=%s\n", v.Handle, v.Kind, v.Role, v.Model)
		return err
	case ActorListResult:
		for _, a := range v.Items {
			_, _ = fmt.Fprintf(w, "%s [%s] role=%s model=%s\n", a.Handle, a.Kind, a.Role, a.Model)
		}
		return nil
	case ProjectView:
		_, err := fmt.Fprintf(w, "proj %s [%s] %s\n", v.Key, v.Status, v.Name)
		return err
	case ProjectListResult:
		for _, p := range v.Items {
			_, _ = fmt.Fprintf(w, "%s [%s] %s\n", p.Key, p.Status, p.Name)
		}
		return nil
	case DeleteProjectResultView:
		_, err := fmt.Fprintf(w, "deleted_project=%s id=%s\n", v.DeletedKey, v.DeletedProjectID)
		return err
	case ProjectBindingView:
		_, err := fmt.Fprintf(w, "bind %s -> %s subpath=%s\n", v.ParentKey, v.ChildKey, v.ScopeSubpath)
		return err
	case []ProjectBindingView:
		for _, b := range v {
			_, _ = fmt.Fprintf(w, "%s -> %s subpath=%s\n", b.ParentKey, b.ChildKey, b.ScopeSubpath)
		}
		return nil
	case UnbindSubprojectResultView:
		_, err := fmt.Fprintf(w, "unbind %s -> %s removed=%t\n", v.ParentProject, v.ChildProject, v.Removed)
		return err
	case InitResultView:
		return renderCompactInitResult(w, v)
	case WorkspaceOverviewView:
		return renderCompactWorkspaceOverview(w, v)
	case LocalProjectBinding:
		_, err := fmt.Fprintf(w, "%s -> %s/%s\n", v.LocalDir, v.WorkspaceID, v.ProjectID)
		return err
	case []LocalProjectBinding:
		for _, b := range v {
			_, _ = fmt.Fprintf(w, "%s -> %s/%s\n", b.LocalDir, b.WorkspaceID, b.ProjectID)
		}
		return nil
	case UnlinkResultView:
		_, err := fmt.Fprintf(w, "unlinked=%d dirs=%s\n", v.Count, strings.Join(v.RemovedDirs, ","))
		return err
	case WorkflowStateView:
		_, err := fmt.Fprintf(w, "state %s [%s] pos=%d\n", v.Name, v.Category, v.Position)
		return err
	case []WorkflowStateView:
		for _, st := range v {
			_, _ = fmt.Fprintf(w, "%d:%s[%s]\n", st.Position, st.Name, st.Category)
		}
		return nil
	case LabelView:
		_, err := fmt.Fprintf(w, "label #%s %s\n", v.Name, v.Color)
		return err
	case []LabelView:
		for _, lb := range v {
			_, _ = fmt.Fprintf(w, "#%s\t%s\t%s\n", lb.Name, lb.Color, lb.Description)
		}
		return nil
	case ObjectiveView:
		_, err := fmt.Fprintln(w, compactObjectiveLine(v))
		return err
	case ObjectiveListResult:
		for _, o := range v.Items {
			_, _ = fmt.Fprintln(w, compactObjectiveLine(o))
		}
		return nil
	case TaskView:
		return renderCompactTaskDetailAt(w, v, now)
	case TaskListResult:
		for _, t := range v.Items {
			_, _ = fmt.Fprintln(w, compactTaskLineAt(t, now))
		}
		return nil
	case NextTaskResult:
		if v.Task == nil {
			_, err := fmt.Fprintln(w, "next=none")
			return err
		}
		return renderCompactTaskDetailAt(w, *v.Task, now)
	case CommentView:
		_, err := fmt.Fprintf(w, "comment %s [%s] @%s: %s\n", v.ID, v.Kind, v.Author, singleLine(v.Body))
		return err
	case CommentListResult:
		for _, c := range v.Items {
			_, _ = fmt.Fprintf(w, "%s [%s] @%s: %s\n", c.ID, c.Kind, c.Author, singleLine(c.Body))
		}
		return nil
	case QuestionView:
		_, _ = fmt.Fprintln(w, compactQuestionLine(v))
		if strings.TrimSpace(v.Context) != "" {
			_, _ = fmt.Fprintf(w, "  ctx: %s\n", singleLine(v.Context))
		}
		if strings.TrimSpace(v.Answer) != "" {
			_, _ = fmt.Fprintf(w, "  ans: %s\n", singleLine(v.Answer))
		}
		return nil
	case QuestionListResult:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintln(w, "questions none")
			return err
		}
		for _, q := range v.Items {
			_, _ = fmt.Fprintln(w, compactQuestionLine(q))
		}
		return nil
	case DeleteQuestionResultView:
		_, err := fmt.Fprintf(w, "deleted_question=%s id=%s\n", v.DeletedKey, v.DeletedQuestionID)
		return err
	case ProjectDigestView:
		return renderCompactDigestAt(w, v, now)
	case BoardView:
		return renderCompactBoardAt(w, v, now)
	case SearchView:
		return renderCompactSearchAt(w, v, now)
	case ExecuteScriptResult:
		return renderCompactExecResult(w, v)
	case LanguageGuideView:
		if v.WrittenToPath != "" {
			_, err := fmt.Fprintf(w, "guide section=%s written=%s\n", v.Section, v.WrittenToPath)
			return err
		}
		_, err := io.WriteString(w, ensureTrailingNewline(v.Markdown))
		return err
	case AuditEventView:
		_, err := fmt.Fprintf(w, "%s %s %s:%s @%s %s\n", v.ID, v.Action, v.EntityType, v.EntityID, v.Actor, v.Summary)
		return err
	case AuditEventListResult:
		for _, ev := range v.Items {
			_, _ = fmt.Fprintf(w, "%s %s %s:%s @%s %s\n", ev.ID, ev.Action, ev.EntityType, ev.EntityID, ev.Actor, ev.Summary)
		}
		return nil
	case MigrationResult:
		_, err := fmt.Fprintf(w, "migrate %s driver=%s version=%d count=%d\n", v.Direction, v.Driver, v.CurrentVersion, v.AppliedCount)
		return err
	case []MigrationStatusEntry:
		for _, m := range v {
			_, _ = fmt.Fprintf(w, "%d\tapplied=%t\t%s\n", m.Version, m.Applied, m.Name)
		}
		return nil
	case DBPingView:
		_, err := fmt.Fprintf(w, "db=%s status=%s latency_ms=%d\n", v.Driver, v.Status, v.LatencyMS)
		return err
	case SnapshotView:
		_, err := fmt.Fprintf(w, "snapshot %s size=%d sha256=%s file=%s\n",
			v.ID, v.SizeBytes, v.ChecksumSHA256[:min(len(v.ChecksumSHA256), 12)], firstNonEmptyCLI(v.Filename, v.ID+".db"))
		return err
	case SnapshotListResult:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintln(w, "snapshots none")
			return err
		}
		for _, s := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%d\t%s\t%s\n",
				s.ID, s.SizeBytes, s.ChecksumSHA256[:min(len(s.ChecksumSHA256), 12)], s.CreatedAt.UTC().Format(time.RFC3339))
		}
		return nil
	case SnapshotVerifyView:
		_, err := fmt.Fprintf(w, "verify %s valid=%t checksum_match=%t integrity_ok=%t size=%d\n",
			v.ID, v.Valid, v.ChecksumMatch, v.IntegrityOK, v.SizeBytes)
		return err
	case SnapshotRestoreView:
		_, err := fmt.Fprintf(w, "restored %s pre_restore_backup=%s size=%d sha256=%s\n",
			v.RestoredID, firstNonEmptyCLI(v.PreRestoreBackupID, "-"), v.SizeBytes, v.ChecksumSHA256[:min(len(v.ChecksumSHA256), 12)])
		return err
	case SnapshotPruneView:
		_, err := fmt.Fprintf(w, "prune_snapshots kept=%d removed=%d\n", v.Kept, v.Removed)
		return err
	case ConfigPathsView:
		_, err := fmt.Fprintf(w, "config_dir=%s config_file=%s local_paths_file=%s local_db_file=%s\n",
			v.ConfigDir, v.ConfigFile, v.LocalPathsFile, v.LocalDBFile)
		return err
	case ConfigShowView:
		_, err := fmt.Fprintf(w, "mode=%s profile=%s instance_id=%s workspace=%s project=%s actor=%s format=%s auth_token=%s db=%s server=%s\n",
			v.Mode, firstNonEmptyCLI(v.Profile, "-"), firstNonEmptyCLI(v.InstanceID, "-"), v.Workspace, v.Project, v.Actor, v.Format, v.AuthToken, v.DBPath, v.ServerURL)
		return err
	case ConfigInitView:
		_, err := fmt.Fprintf(w, "initialized config=%s local_paths=%s overwritten=%t\n",
			v.ConfigFile, v.LocalPathsFile, v.Overwritten)
		return err
	case ConfigProfileView:
		_, err := fmt.Fprintf(w, "profile=%s kind=%s active=%t action=%s target=%s instance_id=%s auth=%s workspace=%s project=%s actor=%s\n",
			firstNonEmptyCLI(v.Name, "default"),
			firstNonEmptyCLI(v.Kind, "local"),
			v.Active,
			firstNonEmptyCLI(v.Action, "show"),
			configProfileTarget(v),
			shortConfigInstanceID(v.InstanceID),
			configProfileAuthDisplay(v, "-"),
			firstNonEmptyCLI(v.Workspace, "-"),
			firstNonEmptyCLI(v.Project, "-"),
			firstNonEmptyCLI(v.Actor, "-"),
		)
		return err
	case ConfigProfileListView:
		_, _ = fmt.Fprintf(w, "profiles count=%d active=%s config=%s\n",
			len(v.Items), firstNonEmptyCLI(v.ActiveProfile, "-"), v.ConfigFile)
		for _, p := range v.Items {
			marker := "-"
			if p.Active {
				marker = "*"
			}
			_, _ = fmt.Fprintf(w, "  %s %s kind=%s target=%s instance_id=%s auth=%s workspace=%s\n",
				marker,
				p.Name,
				firstNonEmptyCLI(p.Kind, "local"),
				configProfileTarget(p),
				shortConfigInstanceID(p.InstanceID),
				configProfileAuthDisplay(p, "-"),
				firstNonEmptyCLI(p.Workspace, "-"),
			)
		}
		return nil
	case MCPToolsView:
		for _, t := range v.Tools {
			_, _ = fmt.Fprintf(w, "tool %s readonly=%t idempotent=%t\n", t.Name, t.ReadOnly, t.Idempotent)
		}
		for _, r := range v.Resources {
			_, _ = fmt.Fprintf(w, "resource %s (%s)\n", r.URI, r.MIMEType)
		}
		return nil
	case MCPGuideView:
		for _, s := range v.Snippets {
			_, _ = fmt.Fprintf(w, "[%s] (%s)\n%s\n", s.Client, s.ConfigPathHint, strings.TrimSpace(s.ConfigSnippet))
		}
		return nil
	case MarkdownDocView:
		if v.Action == "get" {
			if !v.HasMarkdownDoc {
				_, err := fmt.Fprintf(w, "doc %s:%s exists=false\n", v.EntityKind, v.EntityKey)
				return err
			}
			_, err := io.WriteString(w, ensureTrailingNewline(v.Markdown))
			return err
		}
		_, err := fmt.Fprintf(w, "doc %s:%s action=%s exists=%t\n", v.EntityKind, v.EntityKey, v.Action, v.HasMarkdownDoc)
		return err
	case BlueprintBundleView:
		return renderBlueprintBundleMarkdown(w, v)
	case PurgeArchivedView:
		_, err := fmt.Fprintf(w, "purged_archived tasks=%d md_files=%d keys=%s\n",
			v.DeletedTaskCount, v.DeletedMarkdownCount, strings.Join(v.DeletedTaskKeys, ","))
		return err
	case OrphanReportView:
		_, err := fmt.Fprintf(w, "orphans total=%d orphan_task_files=%d missing_task_files=%d orphan_project_files=%d missing_project_files=%d\n",
			v.TotalIssues, v.OrphanTaskFilesCount, v.MissingTaskFilesCount, v.OrphanProjectFilesCount, v.MissingProjectFilesCount)
		return err
	case PruneResultView:
		_, err := fmt.Fprintf(w, "prune dry_run=%t total=%d removed_task_md=%d cleared_task_refs=%d removed_proj_md=%d cleared_proj_refs=%d\n",
			v.DryRun, v.TotalCleaned, v.RemovedTaskFilesCount, v.ClearedTaskRefsCount, v.RemovedProjectFilesCount, v.ClearedProjectRefsCount)
		return err
	case InstallSkillView:
		_, _ = fmt.Fprintf(w, "install skill_sha256=%s skill_installed=%d skill_updated=%d skill_unchanged=%d mcp_installed=%d mcp_updated=%d mcp_unchanged=%d\n",
			v.EmbeddedSHA256, v.InstalledCount, v.UpdatedCount, v.UnchangedCount, v.MCPInstalledCount, v.MCPUpdatedCount, v.MCPUnchangedCount)
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "  skill %s action=%s sha256=%s path=%s\n",
				it.ProviderID, it.Action, it.SHA256[:min(len(it.SHA256), 12)], it.SkillPath)
		}
		for _, m := range v.MCPItems {
			_, _ = fmt.Fprintf(w, "  mcp   %s action=%s cmd=%s path=%s\n",
				m.ProviderID, m.Action, m.Command, m.ConfigPath)
		}
		return nil
	case UninstallSkillView:
		_, _ = fmt.Fprintf(w, "uninstall skill_removed=%d skill_absent=%d mcp_removed=%d mcp_absent=%d\n",
			v.RemovedSkillCount, v.NotFoundSkillCount, v.RemovedMCPCount, v.NotFoundMCPCount)
		for _, it := range v.SkillItems {
			_, _ = fmt.Fprintf(w, "  skill %s action=%s path=%s\n", it.ProviderID, it.Action, it.SkillPath)
		}
		for _, m := range v.MCPItems {
			_, _ = fmt.Fprintf(w, "  mcp   %s action=%s path=%s\n", m.ProviderID, m.Action, m.ConfigPath)
		}
		return nil
	case DoctorReportView:
		instPart := ""
		if strings.TrimSpace(v.InstanceID) != "" {
			instPart = " instance_id=" + strings.TrimSpace(v.InstanceID)
		}
		_, _ = fmt.Fprintf(w, "doctor version=%s mode=%s%s ok=%d warn=%d fail=%d skill_sha256=%s\n",
			v.Version, v.Mode, instPart, v.OKCount, v.WarnCount, v.FailCount, v.EmbeddedSkillSHA256[:min(len(v.EmbeddedSkillSHA256), 12)])
		for _, c := range v.Checks {
			_, _ = fmt.Fprintf(w, "  [%s] %s: %s\n", c.Status, c.Name, c.Summary)
		}
		return nil
	case UpdateCheckView:
		_, err := fmt.Fprintf(w, "update repo=%s status=%s current=%s latest=%s update_available=%t\n",
			v.Repo, v.Status, v.CurrentVersion, v.LatestVersion, v.UpdateAvailable)
		return err
	case DockerImageTagView:
		used := "-"
		if len(v.UsedBy) > 0 {
			used = strings.Join(v.UsedBy, ",")
		}
		_, err := fmt.Fprintf(w, "%s:%s\tsemver=%t\tprerelease=%t\tused_by=%s\n",
			v.Image, v.Tag, v.IsSemver, v.IsPrerelease, used)
		return err
	case DockerImageListView:
		if v.Status == "unpublished" {
			_, err := fmt.Fprintf(w, "images %s status=unpublished (%s)\n", v.Image, v.Message)
			return err
		}
		if len(v.Items) == 0 {
			_, err := fmt.Fprintf(w, "images %s count=0\n", v.Image)
			return err
		}
		for _, it := range v.Items {
			used := "-"
			if len(it.UsedBy) > 0 {
				used = strings.Join(it.UsedBy, ",")
			}
			_, _ = fmt.Fprintf(w, "%s:%s\tsemver=%t\tprerelease=%t\tused_by=%s\n",
				it.Image, it.Tag, it.IsSemver, it.IsPrerelease, used)
		}
		return nil
	case DockerInstallView:
		_, err := fmt.Fprintf(w, "docker_install profile=%s image=%s:%s url=%s db=%s instance_id=%s auth=%t active=%t dry_run=%t\n",
			v.Profile, v.Image, v.Tag, v.ServerURL, v.DBDriver, shortConfigInstanceID(v.InstanceID), v.HasAuth, v.Active, v.DryRun)
		return err
	case DockerStatusItemView:
		_, err := fmt.Fprintf(w, "%s\tstate=%s\thealth=%s\thealthz=%t\turl=%s\timage=%s:%s\tinstance_id=%s\tactive=%t\n",
			v.Profile,
			firstNonEmptyCLI(v.State, "unknown"),
			firstNonEmptyCLI(v.Health, "-"),
			v.HealthzOK,
			firstNonEmptyCLI(v.ServerURL, "-"),
			firstNonEmptyCLI(v.Image, "-"),
			firstNonEmptyCLI(v.Tag, "-"),
			shortConfigInstanceID(v.InstanceID),
			v.Active,
		)
		return err
	case DockerStatusListView:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintln(w, "docker_status none")
			return err
		}
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\tstate=%s\thealth=%s\thealthz=%t\turl=%s\timage=%s:%s\tinstance_id=%s\tactive=%t\n",
				it.Profile,
				firstNonEmptyCLI(it.State, "unknown"),
				firstNonEmptyCLI(it.Health, "-"),
				it.HealthzOK,
				firstNonEmptyCLI(it.ServerURL, "-"),
				firstNonEmptyCLI(it.Image, "-"),
				firstNonEmptyCLI(it.Tag, "-"),
				shortConfigInstanceID(it.InstanceID),
				it.Active,
			)
		}
		return nil
	case DockerActionView:
		_, err := fmt.Fprintf(w, "docker_%s profile=%s container=%s purged_volumes=%t\n",
			v.Action, v.Profile, firstNonEmptyCLI(v.ContainerName, "-"), v.PurgedVolumes)
		return err
	case SyncStatusView:
		return renderCompactSyncStatus(w, v)
	case SyncDiffView:
		return renderCompactSyncDiff(w, v)
	case SyncImportView:
		return renderCompactSyncImport(w, v)
	case IntegrationConnectionView:
		return renderCompactIntegrationConnection(w, v)
	case IntegrationConnectionsListView:
		return renderCompactIntegrationConnectionsList(w, v)
	case IntegrationDeleteConnectionView:
		_, err := fmt.Fprintf(w, "integration_delete provider=%s connection_id=%s deleted=%t\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug), firstNonEmptyCLI(v.ConnectionID, "-"), v.Deleted)
		return err
	case IntegrationSyncRepliesView:
		_, err := fmt.Fprintf(w, "integration_sync_replies provider=%s checked=%d updated=%d new_replies=%d\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug), v.CheckedCount, v.UpdatedCount, v.NewRepliesCount)
		return err
	case IntegrationTestView:
		return renderCompactIntegrationTest(w, v)
	case IntegrationHierarchyView:
		return renderCompactIntegrationHierarchy(w, v)
	case IntegrationBindingView:
		return renderCompactIntegrationBinding(w, v)
	case IntegrationUnbindView:
		_, err := fmt.Fprintf(w, "integration_unbind provider=%s binding=%s list=%s removed=%t\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			firstNonEmptyCLI(v.BindingID, "-"),
			firstNonEmptyCLI(v.ExternalListID, "-"),
			v.Removed,
		)
		return err
	case IntegrationStatusView:
		return renderCompactIntegrationStatus(w, v)
	case IntegrationTriggerSyncView:
		return renderCompactIntegrationTriggerSync(w, v)
	case WebhookConfigView:
		_, err := fmt.Fprintf(w, "webhook_config project=%s token=%s updated=%s\n",
			v.ProjectID, v.SigningToken, formatCompactTime(v.UpdatedAt))
		return err
	case WebhookEventView:
		_, err := fmt.Fprintf(w, "webhook_event type=%s category=%s featured=%t label=%q\n",
			v.EventType, v.Category, v.Featured, singleLine(v.Label))
		return err
	case []WebhookEventView:
		for _, ev := range v {
			if _, err := fmt.Fprintf(w, "webhook_event type=%s category=%s featured=%t label=%q\n",
				ev.EventType, ev.Category, ev.Featured, singleLine(ev.Label)); err != nil {
				return err
			}
		}
		return nil
	case WebhookView:
		_, err := fmt.Fprintf(w, "webhook id=%s enabled=%t status=%s http=%d events=%s url=%s name=%q\n",
			v.ID, v.Enabled, firstNonEmptyCLI(v.LastDeliveryStatus, "idle"), v.LastHTTPStatus,
			strings.Join(v.Events, ","), v.TargetURL, singleLine(v.Name))
		return err
	case []WebhookView:
		for _, wh := range v {
			if _, err := fmt.Fprintf(w, "webhook id=%s enabled=%t status=%s http=%d events=%s url=%s name=%q\n",
				wh.ID, wh.Enabled, firstNonEmptyCLI(wh.LastDeliveryStatus, "idle"), wh.LastHTTPStatus,
				strings.Join(wh.Events, ","), wh.TargetURL, singleLine(wh.Name)); err != nil {
				return err
			}
		}
		return nil
	case WebhookDeliveryView:
		_, err := fmt.Fprintf(w, "webhook_delivery id=%s event=%s status=%s http=%d attempts=%d/%d latency_ms=%d err=%q\n",
			v.ID, v.EventType, v.Status, v.HTTPStatus, v.AttemptCount, v.MaxAttempts, v.DurationMS, singleLine(v.ErrorMessage))
		return err
	case []WebhookDeliveryView:
		for _, d := range v {
			if _, err := fmt.Fprintf(w, "webhook_delivery id=%s event=%s status=%s http=%d attempts=%d/%d latency_ms=%d err=%q\n",
				d.ID, d.EventType, d.Status, d.HTTPStatus, d.AttemptCount, d.MaxAttempts, d.DurationMS, singleLine(d.ErrorMessage)); err != nil {
				return err
			}
		}
		return nil
	case WebhookTestResultView:
		_, err := fmt.Fprintf(w, "webhook_test delivery=%s status=%s http=%d latency_ms=%d webhook=%s err=%q\n",
			v.Delivery.ID, v.Delivery.Status, v.Delivery.HTTPStatus, v.Delivery.DurationMS, v.Webhook.ID, singleLine(v.Delivery.ErrorMessage))
		return err
	default:
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", data)
		return err
	}
}

func renderCompactTaskDetailAt(w io.Writer, v TaskView, now time.Time) error {
	holder := ""
	var leaseExpiresAt *time.Time
	if v.Lease != nil {
		holder = v.Lease.Holder
		if !v.Lease.ExpiresAt.IsZero() {
			exp := v.Lease.ExpiresAt
			leaseExpiresAt = &exp
		}
	}
	sum := TaskSummaryView{
		ID:             v.ID,
		Key:            v.Key,
		ExternalID:     v.ExternalID,
		Title:          v.Title,
		State:          v.State,
		Category:       v.Category,
		Priority:       v.Priority,
		ObjectiveKey:   v.ObjectiveKey,
		ParentKey:      v.ParentKey,
		Assignee:       v.Assignee,
		Holder:         holder,
		LeaseExpiresAt: leaseExpiresAt,
		Labels:         v.Labels,
		Blocked:        v.Blocked,
		BlockedBy:      v.BlockedBy,
		GitBranch:      v.GitBranch,
	}
	_, _ = fmt.Fprintln(w, compactTaskLineAt(sum, now))
	if v.Acceptance != "" {
		_, _ = fmt.Fprintf(w, "  accept: %s\n", singleLine(v.Acceptance))
	}
	for _, st := range v.Subtasks {
		_, _ = fmt.Fprintf(w, "  sub: %s\n", compactTaskLineAt(st, now))
	}
	for _, q := range v.Questions {
		_, _ = fmt.Fprintf(w, "  q: %s\n", compactQuestionLine(q))
		if strings.EqualFold(q.Status, "answered") && strings.TrimSpace(q.Answer) != "" {
			_, _ = fmt.Fprintf(w, "  q-ans: %s\n", singleLine(q.Answer))
		} else if strings.EqualFold(q.Status, "submitted") && strings.TrimSpace(q.SubmittedNote) != "" {
			_, _ = fmt.Fprintf(w, "  q-sub: %s\n", singleLine(q.SubmittedNote))
		}
	}
	return nil
}

func renderCompactDigestAt(w io.Writer, v ProjectDigestView, now time.Time) error {
	var counts []string
	keys := make([]string, 0, len(v.CountsByState))
	for k := range v.CountsByState {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		counts = append(counts, fmt.Sprintf("%s=%d", k, v.CountsByState[k]))
	}
	openQ := max(v.OpenQuestionsCount, len(v.OpenQuestions))
	extra := ""
	if openQ > 0 {
		extra = fmt.Sprintf(" open_questions=%d", openQ)
	}
	if v.GitBranch != "" {
		extra += " branch=" + singleLine(v.GitBranch)
	}
	_, _ = fmt.Fprintf(w, "DIGEST %s [%s]%s\n", v.ProjectKey, strings.Join(counts, " "), extra)
	for _, o := range v.Objectives {
		_, _ = fmt.Fprintf(w, "OBJ %s\n", compactObjectiveLine(o))
	}
	for _, l := range v.ActiveLeases {
		_, _ = fmt.Fprintf(w, "LEASE %s\n", compactTaskLineAt(l, now))
	}
	for _, r := range v.ReadyQueue {
		_, _ = fmt.Fprintf(w, "READY %s\n", compactTaskLineAt(r, now))
	}
	for _, b := range v.BlockedTasks {
		_, _ = fmt.Fprintf(w, "BLOCKED %s\n", compactTaskLineAt(b, now))
	}
	for _, q := range v.OpenQuestions {
		_, _ = fmt.Fprintf(w, "QUESTION %s\n", compactQuestionLine(q))
	}
	return nil
}

func renderCompactBoardAt(w io.Writer, v BoardView, now time.Time) error {
	sc := v.StateCounts
	extra := ""
	if sc.Archived > 0 {
		extra += fmt.Sprintf(" archived=%d", sc.Archived)
	}
	if v.OrphanIssuesCount > 0 {
		extra += fmt.Sprintf(" orphans=%d", v.OrphanIssuesCount)
	}
	if v.ActiveBranch != "" {
		extra += " branch=" + singleLine(v.ActiveBranch)
		if v.TotalUnfilteredTasks > 0 {
			extra += fmt.Sprintf(" branch_tasks=%d/%d", v.TotalTasks, v.TotalUnfilteredTasks)
		}
	}
	if sc.Total > 0 || sc.Archived > 0 {
		_, _ = fmt.Fprintf(w, "BOARD %s (%s) total=%d backlog=%d planned=%d in_progress=%d review=%d blocked=%d done=%d canceled=%d claims=%d%s\n",
			v.Project.Key, v.Project.Name,
			sc.Total, sc.Backlog, sc.Planned, sc.InProgress, sc.InReview, sc.Blocked, sc.Done, sc.Canceled, sc.ActiveClaims, extra)
	} else {
		_, _ = fmt.Fprintf(w, "BOARD %s (%s) tasks=%d claims=%d blocked=%d%s\n",
			v.Project.Key, v.Project.Name, v.TotalTasks, v.ActiveClaims, v.BlockedCount, extra)
	}
	for _, wt := range v.Worktrees {
		_, _ = fmt.Fprintf(w, "WORKTREE %s branch=%s sha=%s\n", wt.Path, wt.Branch, wt.ShortSHA)
	}
	for _, sub := range v.Subprojects {
		rc := sub.Counts
		_, _ = fmt.Fprintf(w, "SUBPROJ %s subpath=%s total=%d backlog=%d planned=%d in_progress=%d review=%d blocked=%d done=%d\n",
			sub.Project.Key, sub.ScopeSubpath, rc.Total, rc.Backlog, rc.Planned, rc.InProgress, rc.InReview, rc.Blocked, rc.Done)
	}
	for _, o := range v.Objectives {
		_, _ = fmt.Fprintf(w, "GOAL %s\n", compactObjectiveLine(o))
	}
	for _, col := range v.Columns {
		if col.TotalCount == 0 {
			continue
		}
		_, _ = fmt.Fprintf(w, "[%s:%d]\n", col.State, col.TotalCount)
		for _, t := range col.Tasks {
			_, _ = fmt.Fprintf(w, "  %s\n", compactTaskLineAt(t, now))
		}
		if col.OmittedCount > 0 {
			_, _ = fmt.Fprintf(w, "  ... +%d more\n", col.OmittedCount)
		}
	}
	return nil
}

func renderCompactSearchAt(w io.Writer, v SearchView, now time.Time) error {
	if v.Scope == "sdk" {
		for _, m := range v.SDKMethods {
			_, _ = fmt.Fprintf(w, "%s — %s (e.g. %s)\n", m.Signature, m.Summary, m.Example)
		}
		return nil
	}
	if v.ActiveBranch != "" {
		_, _ = fmt.Fprintf(w, "BRANCH %s\n", singleLine(v.ActiveBranch))
	}
	for _, g := range v.Goals {
		_, _ = fmt.Fprintf(w, "GOAL %s\n", compactObjectiveLine(g))
	}
	for _, q := range v.Questions {
		_, _ = fmt.Fprintf(w, "QUESTION %s\n", compactQuestionLine(q))
	}
	for _, t := range v.Tasks {
		_, _ = fmt.Fprintln(w, compactTaskLineAt(t, now))
	}
	if len(v.Goals) == 0 && len(v.Questions) == 0 && len(v.Tasks) == 0 {
		_, _ = fmt.Fprintf(w, "search(%q) matches=0\n", v.Query)
	}
	return nil
}

func renderCompactExecResult(w io.Writer, v ExecuteScriptResult) error {
	if v.FormattedSummary != "" {
		_, err := io.WriteString(w, ensureTrailingNewline(v.FormattedSummary))
		return err
	}
	mode := "commit"
	if v.DryRun {
		mode = "dry_run"
	}
	_, err := fmt.Fprintf(w, "code mode=%s mutations=%d\n", mode, v.AppliedCount)
	return err
}

func renderTSV(w io.Writer, payload any) error {
	switch v := payload.(type) {
	case WorkspaceListResult:
		for _, ws := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", ws.ID, ws.Slug, ws.Name)
		}
		return nil
	case ActorListResult:
		for _, a := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", a.Handle, a.Kind, a.Role, a.Model)
		}
		return nil
	case ProjectListResult:
		for _, p := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", p.Key, p.Status, p.Name)
		}
		return nil
	case []ProjectBindingView:
		for _, b := range v {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", b.ParentKey, b.ChildKey, b.ScopeSubpath)
		}
		return nil
	case WorkspaceOverviewView:
		for _, row := range flattenProjectSummaries(v.Projects) {
			rc := row.Counts
			_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
				row.Project.Key, row.ScopeSubpath, rc.Total, rc.Backlog, rc.Planned, rc.InProgress, rc.InReview, rc.Blocked, rc.Done)
		}
		return nil
	case []WorkflowStateView:
		for _, st := range v {
			_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", st.Position, st.Name, st.Category, st.Color)
		}
		return nil
	case []LabelView:
		for _, lb := range v {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", lb.Name, lb.Color, lb.Description)
		}
		return nil
	case ObjectiveListResult:
		for _, o := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d/%d\t%s\n", o.Key, o.Kind, o.Status, o.CompletedTasks, o.TotalTasks, o.Title)
		}
		return nil
	case TaskListResult:
		for _, t := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\tP%d\t%s\t%s\t%s\n", t.Key, t.Priority, t.State, t.Holder, t.Title)
		}
		return nil
	case QuestionView:
		_, err := fmt.Fprintf(w, "%s\tP%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			firstNonEmptyCLI(v.Key, v.ID, "-"),
			v.Priority,
			firstNonEmptyCLI(v.Status, "open"),
			firstNonEmptyCLI(v.AskedBy, "-"),
			firstNonEmptyCLI(v.AnsweredBy, "-"),
			firstNonEmptyCLI(v.ObjectiveKey, "-"),
			firstNonEmptyCLI(v.TaskKey, "-"),
			singleLine(v.Title),
			singleLine(firstNonEmptyCLI(v.Context, "-")),
			singleLine(firstNonEmptyCLI(v.Answer, "-")),
		)
		return err
	case QuestionListResult:
		for _, q := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\tP%d\t%s\t%s\t%s\t%s\t%s\n",
				firstNonEmptyCLI(q.Key, q.ID, "-"),
				q.Priority,
				firstNonEmptyCLI(q.Status, "open"),
				firstNonEmptyCLI(q.AskedBy, "-"),
				firstNonEmptyCLI(q.ObjectiveKey, "-"),
				firstNonEmptyCLI(q.TaskKey, "-"),
				singleLine(q.Title),
			)
		}
		return nil
	case DeleteQuestionResultView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\n", v.WorkspaceID, firstNonEmptyCLI(v.DeletedKey, "-"), v.DeletedQuestionID)
		return err
	case []MigrationStatusEntry:
		for _, m := range v {
			_, _ = fmt.Fprintf(w, "%d\t%t\t%s\n", m.Version, m.Applied, m.Name)
		}
		return nil
	case SnapshotView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n",
			v.ID, firstNonEmptyCLI(v.Filename, v.ID+".db"), v.SizeBytes, v.ChecksumSHA256, v.CreatedAt.UTC().Format(time.RFC3339))
		return err
	case SnapshotListResult:
		for _, s := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n",
				s.ID, firstNonEmptyCLI(s.Filename, s.ID+".db"), s.SizeBytes, s.ChecksumSHA256, s.CreatedAt.UTC().Format(time.RFC3339))
		}
		return nil
	case SnapshotVerifyView:
		_, err := fmt.Fprintf(w, "%s\t%t\t%t\t%t\t%d\t%s\n",
			v.ID, v.Valid, v.ChecksumMatch, v.IntegrityOK, v.SizeBytes, v.ActualSHA256)
		return err
	case SnapshotRestoreView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n",
			v.RestoredID, firstNonEmptyCLI(v.PreRestoreBackupID, "-"), v.SizeBytes, v.ChecksumSHA256, v.TargetPath)
		return err
	case SnapshotPruneView:
		_, err := fmt.Fprintf(w, "%d\t%d\n", v.Kept, v.Removed)
		return err
	case AuditEventListResult:
		for _, ev := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", ev.ID, ev.Action, ev.EntityType, ev.EntityID, ev.Actor)
		}
		return nil
	case ConfigProfileView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%t\t%s\t%s\t%s\t%s\t%s\n",
			firstNonEmptyCLI(v.Name, "default"),
			firstNonEmptyCLI(v.Kind, "local"),
			v.Active,
			firstNonEmptyCLI(v.Action, "show"),
			configProfileTarget(v),
			shortConfigInstanceID(v.InstanceID),
			configProfileAuthDisplay(v, "-"),
			firstNonEmptyCLI(v.Workspace, "-"),
		)
		return err
	case ConfigProfileListView:
		for _, p := range v.Items {
			marker := "-"
			if p.Active {
				marker = "*"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\t%s\t%s\t%s\n",
				marker,
				p.Name,
				firstNonEmptyCLI(p.Kind, "local"),
				p.Active,
				configProfileTarget(p),
				shortConfigInstanceID(p.InstanceID),
				configProfileAuthDisplay(p, "-"),
				firstNonEmptyCLI(p.Workspace, "-"),
			)
		}
		return nil
	case DockerImageTagView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%t\t%t\t%s\n",
			v.Image, v.Tag, v.IsSemver, v.IsPrerelease, firstNonEmptyCLI(strings.Join(v.UsedBy, ","), "-"))
		return err
	case DockerImageListView:
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%t\t%t\t%s\n",
				it.Image, it.Tag, it.IsSemver, it.IsPrerelease, firstNonEmptyCLI(strings.Join(it.UsedBy, ","), "-"))
		}
		return nil
	case DockerInstallView:
		_, err := fmt.Fprintf(w, "%s\t%s:%s\t%s\t%s\t%s\t%t\t%t\n",
			v.Profile, v.Image, v.Tag, v.DBDriver, v.ServerURL, shortConfigInstanceID(v.InstanceID), v.Active, v.DryRun)
		return err
	case DockerStatusItemView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\t%s:%s\t%s\t%t\n",
			v.Profile,
			firstNonEmptyCLI(v.State, "unknown"),
			firstNonEmptyCLI(v.Health, "-"),
			v.HealthzOK,
			firstNonEmptyCLI(v.ServerURL, "-"),
			firstNonEmptyCLI(v.Image, "-"),
			firstNonEmptyCLI(v.Tag, "-"),
			shortConfigInstanceID(v.InstanceID),
			v.Active,
		)
		return err
	case DockerStatusListView:
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\t%s:%s\t%s\t%t\n",
				it.Profile,
				firstNonEmptyCLI(it.State, "unknown"),
				firstNonEmptyCLI(it.Health, "-"),
				it.HealthzOK,
				firstNonEmptyCLI(it.ServerURL, "-"),
				firstNonEmptyCLI(it.Image, "-"),
				firstNonEmptyCLI(it.Tag, "-"),
				shortConfigInstanceID(it.InstanceID),
				it.Active,
			)
		}
		return nil
	case DockerActionView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%t\n",
			v.Action, v.Profile, firstNonEmptyCLI(v.ContainerName, "-"), v.PurgedVolumes)
		return err
	case SyncStatusView:
		_, err := fmt.Fprintf(w, "%s\t%t\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%d\n",
			v.Status,
			v.Identical,
			v.SourceEndpoint,
			v.SourceInstanceID,
			v.SourceFingerprintSHA256,
			v.SourceCounts.Total(),
			v.TargetEndpoint,
			v.TargetInstanceID,
			v.TargetFingerprintSHA256,
			v.TargetCounts.Total(),
		)
		return err
	case SyncDiffView:
		_, err := fmt.Fprintf(w, "%t\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n",
			v.Identical,
			v.Diff.Created,
			v.Diff.Updated,
			v.Diff.Deleted,
			v.SourceInstanceID,
			v.TargetInstanceID,
			v.SourceFingerprintSHA256,
			v.TargetFingerprintAfterSHA256,
		)
		return err
	case SyncImportView:
		_, err := fmt.Fprintf(w, "%t\t%t\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n",
			v.Applied,
			v.DryRun,
			v.Diff.Created,
			v.Diff.Updated,
			v.Diff.Deleted,
			firstNonEmptyCLI(v.PreSyncSnapshotID, "-"),
			v.SourceInstanceID,
			v.TargetInstanceID,
			v.TargetFingerprintAfterSHA256,
		)
		return err
	case IntegrationConnectionView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%t\t%s\t%t\t%d\t%s\t%s\n",
			firstNonEmptyCLI(v.ID, "-"),
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			v.Enabled,
			firstNonEmptyCLI(v.APITokenHint, "-"),
			v.HasAPIToken,
			v.PollIntervalSeconds,
			firstNonEmptyCLI(v.DefaultTeamName, v.DefaultTeamID, "-"),
			firstNonEmptyCLI(v.APIBaseURL, "-"),
		)
		return err
	case IntegrationConnectionsListView:
		for _, c := range v.Connections {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%s\t%d\n",
				firstNonEmptyCLI(c.ID, "-"),
				firstNonEmptyCLI(c.Provider, clickupProviderSlug),
				singleLine(firstNonEmptyCLI(c.DisplayName, "-")),
				c.Enabled,
				firstNonEmptyCLI(c.APITokenHint, "-"),
				c.PollIntervalSeconds,
			)
		}
		return nil
	case IntegrationDeleteConnectionView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%t\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug), firstNonEmptyCLI(v.ConnectionID, "-"), v.Deleted)
		return err
	case IntegrationSyncRepliesView:
		_, err := fmt.Fprintf(w, "%s\t%d\t%d\t%d\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug), v.CheckedCount, v.UpdatedCount, v.NewRepliesCount)
		return err
	case IntegrationTestView:
		_, err := fmt.Fprintf(w, "%s\t%t\t%s\t%s\t%d\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			v.OK,
			firstNonEmptyCLI(v.User.Username, "-"),
			firstNonEmptyCLI(v.User.ID, "-"),
			len(v.Teams),
		)
		return err
	case IntegrationHierarchyView:
		prov := firstNonEmptyCLI(v.Provider, clickupProviderSlug)
		for _, tm := range v.Teams {
			for _, sp := range tm.Spaces {
				for _, fl := range sp.Folders {
					for _, l := range fl.Lists {
						_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
							prov,
							firstNonEmptyCLI(tm.ID, "-"),
							singleLine(firstNonEmptyCLI(tm.Name, "-")),
							firstNonEmptyCLI(sp.ID, "-"),
							singleLine(firstNonEmptyCLI(sp.Name, "-")),
							firstNonEmptyCLI(fl.ID, "-"),
							singleLine(firstNonEmptyCLI(fl.Name, "-")),
							firstNonEmptyCLI(l.ID, "-"),
							singleLine(firstNonEmptyCLI(l.Name, "-")),
							singleLine(joinIntegrationStatusNames(l.Statuses)),
						)
					}
				}
				for _, l := range sp.FolderlessLists {
					_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t-\t-\t%s\t%s\t%s\n",
						prov,
						firstNonEmptyCLI(tm.ID, "-"),
						singleLine(firstNonEmptyCLI(tm.Name, "-")),
						firstNonEmptyCLI(sp.ID, "-"),
						singleLine(firstNonEmptyCLI(sp.Name, "-")),
						firstNonEmptyCLI(l.ID, "-"),
						singleLine(firstNonEmptyCLI(l.Name, "-")),
						singleLine(joinIntegrationStatusNames(l.Statuses)),
					)
				}
			}
		}
		return nil
	case IntegrationBindingView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%t\n",
			v.ID,
			v.ProjectID,
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			v.ExternalListID,
			firstNonEmptyCLI(v.ExternalListName, "-"),
			firstNonEmptyCLI(v.SyncDirection, "two_way_status"),
			v.Enabled,
		)
		return err
	case IntegrationUnbindView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%t\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			firstNonEmptyCLI(v.BindingID, "-"),
			firstNonEmptyCLI(v.ExternalListID, "-"),
			v.Removed,
		)
		return err
	case IntegrationStatusView:
		prov := firstNonEmptyCLI(v.Provider, clickupProviderSlug)
		if v.Connection == nil {
			_, _ = fmt.Fprintf(w, "connection\t%s\tfalse\t-\tfalse\t0\t-\t-\t%d\n", prov, len(v.Bindings))
		} else {
			_, _ = fmt.Fprintf(w, "connection\t%s\t%t\t%s\t%t\t%d\t%s\t%s\t%d\n",
				firstNonEmptyCLI(v.Connection.Provider, prov),
				v.Connection.Enabled,
				firstNonEmptyCLI(v.Connection.APITokenHint, "-"),
				v.Connection.HasAPIToken,
				v.Connection.PollIntervalSeconds,
				singleLine(firstNonEmptyCLI(v.Connection.DefaultTeamName, v.Connection.DefaultTeamID, "-")),
				firstNonEmptyCLI(v.Connection.APIBaseURL, "-"),
				len(v.Bindings),
			)
		}
		for _, b := range v.Bindings {
			_, _ = fmt.Fprintf(w, "binding\t%s\t%s\t%s\t%s\t%s\t%s\t%t\t%s\n",
				b.ID,
				b.ProjectID,
				firstNonEmptyCLI(b.Provider, prov),
				b.ExternalListID,
				singleLine(firstNonEmptyCLI(b.ExternalListName, "-")),
				firstNonEmptyCLI(b.SyncDirection, "two_way_status"),
				b.Enabled,
				firstNonEmptyCLI(b.LastSyncStatus, "idle"),
			)
		}
		return nil
	case IntegrationTriggerSyncView:
		s := v.Summary
		_, err := fmt.Fprintf(w, "%s\t%t\t%d\t%d\t%d\t%d\t%d\t%d\t%d\n",
			firstNonEmptyCLI(v.Provider, s.Provider, clickupProviderSlug),
			s.DryRun,
			s.Fetched,
			s.Created,
			s.Updated,
			s.Pushed,
			s.Drifted,
			s.Skipped,
			s.Errors,
		)
		return err
	case WebhookConfigView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\n",
			v.ProjectID, v.SigningToken, formatCompactTime(v.UpdatedAt))
		return err
	case WebhookEventView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%t\t%s\n",
			v.EventType, v.Category, v.Featured, singleLine(v.Description))
		return err
	case []WebhookEventView:
		for _, ev := range v {
			if _, err := fmt.Fprintf(w, "%s\t%s\t%t\t%s\n",
				ev.EventType, ev.Category, ev.Featured, singleLine(ev.Description)); err != nil {
				return err
			}
		}
		return nil
	case WebhookView:
		_, err := fmt.Fprintf(w, "%s\t%t\t%s\t%d\t%s\t%s\t%s\n",
			v.ID, v.Enabled, firstNonEmptyCLI(v.LastDeliveryStatus, "idle"), v.LastHTTPStatus,
			strings.Join(v.Events, ","), singleLine(firstNonEmptyCLI(v.Name, "-")), v.TargetURL)
		return err
	case []WebhookView:
		for _, wh := range v {
			if _, err := fmt.Fprintf(w, "%s\t%t\t%s\t%d\t%s\t%s\t%s\n",
				wh.ID, wh.Enabled, firstNonEmptyCLI(wh.LastDeliveryStatus, "idle"), wh.LastHTTPStatus,
				strings.Join(wh.Events, ","), singleLine(firstNonEmptyCLI(wh.Name, "-")), wh.TargetURL); err != nil {
				return err
			}
		}
		return nil
	case WebhookDeliveryView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d/%d\t%d\t%s\t%s\n",
			v.ID, v.EventType, v.Status, v.HTTPStatus, v.AttemptCount, v.MaxAttempts, v.DurationMS,
			formatCompactTime(v.CreatedAt), singleLine(firstNonEmptyCLI(v.ErrorMessage, "-")))
		return err
	case []WebhookDeliveryView:
		for _, d := range v {
			if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d/%d\t%d\t%s\t%s\n",
				d.ID, d.EventType, d.Status, d.HTTPStatus, d.AttemptCount, d.MaxAttempts, d.DurationMS,
				formatCompactTime(d.CreatedAt), singleLine(firstNonEmptyCLI(d.ErrorMessage, "-"))); err != nil {
				return err
			}
		}
		return nil
	case WebhookTestResultView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\n",
			v.Delivery.ID, v.Delivery.Status, v.Delivery.HTTPStatus, v.Delivery.DurationMS,
			v.Webhook.ID, singleLine(firstNonEmptyCLI(v.Delivery.ErrorMessage, "-")))
		return err
	default:
		return renderCompact(w, payload)
	}
}

func renderMarkdownAt(w io.Writer, payload any, now time.Time) error {
	switch v := payload.(type) {
	case WorkspaceOverviewView:
		return renderMarkdownWorkspaceOverview(w, v)
	case BoardView:
		_, _ = fmt.Fprintf(w, "# Board: %s (%s)\n\n", v.Project.Name, v.Project.Key)
		if v.ActiveBranch != "" {
			if v.TotalUnfilteredTasks > 0 {
				_, _ = fmt.Fprintf(w, "- **Branch**: `%s` (%d/%d tasks — pass `--all-branches` for all)\n", v.ActiveBranch, v.TotalTasks, v.TotalUnfilteredTasks)
			} else {
				_, _ = fmt.Fprintf(w, "- **Branch**: `%s` (pass `--all-branches` for all)\n", v.ActiveBranch)
			}
		}
		sc := v.StateCounts
		if sc.Total > 0 {
			_, _ = fmt.Fprintf(w, "- **Total**: %d | **Backlog**: %d | **Planned**: %d | **In Progress**: %d | **Review**: %d | **Blocked**: %d | **Done**: %d | **Active Claims**: %d\n\n",
				sc.Total, sc.Backlog, sc.Planned, sc.InProgress, sc.InReview, sc.Blocked, sc.Done, sc.ActiveClaims)
		} else {
			_, _ = fmt.Fprintf(w, "- **Total Tasks**: %d | **Active Claims**: %d | **Blocked**: %d\n\n", v.TotalTasks, v.ActiveClaims, v.BlockedCount)
		}
		if len(v.Objectives) > 0 {
			_, _ = fmt.Fprintln(w, "## Strategic Goals & Milestones")
			for _, o := range v.Objectives {
				_, _ = fmt.Fprintf(w, "- **%s** (%s, %s): %s — `%s`\n", o.Key, o.Kind, o.Status, o.Title, progressBar(o.CompletedTasks, o.TotalTasks, 10))
			}
			_, _ = fmt.Fprintln(w)
		}
		for _, col := range v.Columns {
			if col.TotalCount == 0 {
				continue
			}
			_, _ = fmt.Fprintf(w, "## %s (%d)\n", col.State, col.TotalCount)
			for _, t := range col.Tasks {
				_, _ = fmt.Fprintf(w, "- %s\n", compactTaskLineAt(t, now))
			}
			if col.OmittedCount > 0 {
				_, _ = fmt.Fprintf(w, "- _+%d more omitted_\n", col.OmittedCount)
			}
			_, _ = fmt.Fprintln(w)
		}
		return nil
	case LanguageGuideView:
		if v.WrittenToPath != "" {
			_, err := fmt.Fprintf(w, "Wrote Flowsk Code Mode (%s) guide to `%s`.\n", v.Section, v.WrittenToPath)
			return err
		}
		_, err := io.WriteString(w, ensureTrailingNewline(v.Markdown))
		return err
	case QuestionView:
		return renderMarkdownQuestion(w, v)
	case QuestionListResult:
		return renderMarkdownQuestionList(w, v)
	case DeleteQuestionResultView:
		_, err := fmt.Fprintf(w, "Deleted question `%s` (`%s`).\n",
			firstNonEmptyCLI(v.DeletedKey, v.DeletedQuestionID), v.DeletedQuestionID)
		return err
	case ProjectDigestView:
		return renderMarkdownDigestAt(w, v, now)
	case BlueprintBundleView:
		return renderBlueprintBundleMarkdown(w, v)
	case SnapshotListResult:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintln(w, "_No snapshots found._")
			return err
		}
		_, _ = fmt.Fprintln(w, "## Snapshots\n\n| ID | Size (bytes) | SHA-256 | Created At |")
		_, _ = fmt.Fprintln(w, "| :--- | ---: | :--- | :--- |")
		for _, s := range v.Items {
			_, _ = fmt.Fprintf(w, "| `%s` | %d | `%s` | `%s` |\n",
				escapeCLITableCell(s.ID), s.SizeBytes, escapeCLITableCell(s.ChecksumSHA256), s.CreatedAt.UTC().Format(time.RFC3339))
		}
		return nil
	case ConfigProfileView:
		return renderMarkdownConfigProfile(w, v)
	case ConfigProfileListView:
		return renderMarkdownConfigProfileList(w, v)
	case DockerImageTagView:
		return renderMarkdownDockerImageList(w, DockerImageListView{
			Image:  v.Image,
			Status: "ok",
			Items:  []DockerImageTagView{v},
		})
	case DockerImageListView:
		return renderMarkdownDockerImageList(w, v)
	case DockerInstallView:
		return renderMarkdownDockerInstall(w, v)
	case DockerStatusItemView:
		return renderMarkdownDockerStatusList(w, DockerStatusListView{
			Items: []DockerStatusItemView{v},
		})
	case DockerStatusListView:
		return renderMarkdownDockerStatusList(w, v)
	case DockerActionView:
		return renderMarkdownDockerAction(w, v)
	case ConfigShowView:
		return renderMarkdownConfigShow(w, v)
	case DoctorReportView:
		return renderMarkdownDoctorReport(w, v)
	case SyncStatusView:
		return renderMarkdownSyncStatus(w, v)
	case SyncDiffView:
		return renderMarkdownSyncDiff(w, v)
	case SyncImportView:
		return renderMarkdownSyncImport(w, v)
	case IntegrationConnectionView:
		return renderMarkdownIntegrationConnection(w, v)
	case IntegrationConnectionsListView:
		_, _ = fmt.Fprintf(w, "## Integration Connections (`%s`, %d)\n\n", escapeCLITableCell(firstNonEmptyCLI(v.Provider, clickupProviderSlug)), len(v.Connections))
		for _, c := range v.Connections {
			_, _ = fmt.Fprintf(w, "- `%s` **%s** (enabled=`%t`, token=`%s`, poll=`%ds`)\n",
				escapeCLITableCell(c.ID), escapeCLITableCell(firstNonEmptyCLI(c.DisplayName, "ClickUp")),
				c.Enabled, escapeCLITableCell(firstNonEmptyCLI(c.APITokenHint, "none")), c.PollIntervalSeconds)
		}
		return nil
	case IntegrationDeleteConnectionView:
		_, err := fmt.Fprintf(w, "- **Deleted Connection**: `%s` (`%s`, deleted=%t)\n",
			escapeCLITableCell(firstNonEmptyCLI(v.ConnectionID, "-")), escapeCLITableCell(firstNonEmptyCLI(v.Provider, clickupProviderSlug)), v.Deleted)
		return err
	case IntegrationSyncRepliesView:
		_, err := fmt.Fprintf(w, "## Question Reply Sync (`%s`)\n\n- **Checked**: %d | **Updated**: %d | **New Replies**: %d\n",
			escapeCLITableCell(firstNonEmptyCLI(v.Provider, clickupProviderSlug)), v.CheckedCount, v.UpdatedCount, v.NewRepliesCount)
		return err
	case IntegrationTestView:
		return renderMarkdownIntegrationTest(w, v)
	case IntegrationHierarchyView:
		return renderMarkdownIntegrationHierarchy(w, v)
	case IntegrationBindingView:
		return renderMarkdownIntegrationBinding(w, v)
	case IntegrationUnbindView:
		_, err := fmt.Fprintf(w, "- **Unbound**: `%s` list `%s` (`%s`, removed=%t)\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			firstNonEmptyCLI(v.ExternalListID, "-"),
			firstNonEmptyCLI(v.BindingID, "-"),
			v.Removed,
		)
		return err
	case IntegrationStatusView:
		return renderMarkdownIntegrationStatus(w, v)
	case IntegrationTriggerSyncView:
		return renderMarkdownIntegrationTriggerSync(w, v)
	default:
		return renderHumanAt(w, payload, now)
	}
}

func renderMarkdownQuestion(w io.Writer, v QuestionView) error {
	_, _ = fmt.Fprintf(w, "## %s: %s\n\n", firstNonEmptyCLI(v.Key, v.ID, "-"), escapeCLITableCell(v.Title))
	_, _ = fmt.Fprintf(w, "- **Status**: `%s` | **Priority**: `P%d`\n", firstNonEmptyCLI(v.Status, "open"), v.Priority)
	if v.ObjectiveKey != "" {
		_, _ = fmt.Fprintf(w, "- **Objective**: `%s`\n", v.ObjectiveKey)
	}
	if len(v.TaskKeys) > 1 {
		_, _ = fmt.Fprintf(w, "- **Tasks**: %s\n", strings.Join(v.TaskKeys, ", "))
	} else if v.TaskKey != "" {
		_, _ = fmt.Fprintf(w, "- **Task**: `%s`\n", v.TaskKey)
	}
	if v.AnswerMode == "single_select" || v.AnswerMode == "multi_select" {
		_, _ = fmt.Fprintf(w, "- **Mode**: `%s`\n", v.AnswerMode)
	}
	if v.GitBranch != "" {
		_, _ = fmt.Fprintf(w, "- **Branch**: `%s`\n", v.GitBranch)
	}
	if v.AskedBy != "" {
		_, _ = fmt.Fprintf(w, "- **Asked By**: `@%s`\n", v.AskedBy)
	}
	if v.AnsweredBy != "" {
		_, _ = fmt.Fprintf(w, "- **Answered By**: `@%s`\n", v.AnsweredBy)
	}
	if v.AnsweredAt != nil && !v.AnsweredAt.IsZero() {
		_, _ = fmt.Fprintf(w, "- **Answered At**: `%s`\n", v.AnsweredAt.UTC().Format(time.RFC3339))
	}
	if strings.TrimSpace(v.Context) != "" {
		_, _ = fmt.Fprintf(w, "\n### Context\n\n%s\n", strings.TrimSpace(v.Context))
	}
	if len(v.Options) > 0 {
		_, _ = fmt.Fprintln(w, "\n### Options")
		sel := make(map[string]struct{}, len(v.SelectedOptionIDs))
		for _, id := range v.SelectedOptionIDs {
			sel[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
		}
		for _, opt := range v.Options {
			_, checked := sel[strings.ToLower(strings.TrimSpace(opt.ID))]
			box := "( )"
			if v.AnswerMode == "multi_select" {
				box = "[ ]"
				if checked {
					box = "[x]"
				}
			} else if checked {
				box = "(x)"
			}
			rec := ""
			if opt.Recommended {
				rec = " *(recommended)*"
			}
			desc := ""
			if strings.TrimSpace(opt.Description) != "" {
				desc = " — " + strings.TrimSpace(opt.Description)
			}
			_, _ = fmt.Fprintf(w, "- %s `%s` **%s**%s%s\n", box, opt.ID, opt.Label, rec, desc)
		}
	}
	if strings.TrimSpace(v.Answer) != "" {
		_, _ = fmt.Fprintf(w, "\n### Answer\n\n%s\n", strings.TrimSpace(v.Answer))
	}
	return nil
}

func renderMarkdownQuestionList(w io.Writer, v QuestionListResult) error {
	if len(v.Items) == 0 {
		_, err := fmt.Fprintln(w, "_No questions._")
		return err
	}
	_, _ = fmt.Fprintln(w, "## Questions\n\n| Key | Priority | Status | Asked By | Link | Title |")
	_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- | :--- | :--- | :--- |")
	for _, q := range v.Items {
		askedBy := "-"
		if q.AskedBy != "" {
			askedBy = "@" + q.AskedBy
		}
		_, _ = fmt.Fprintf(w, "| `%s` | `P%d` | `%s` | %s | %s | %s |\n",
			escapeCLITableCell(firstNonEmptyCLI(q.Key, q.ID, "-")),
			q.Priority,
			escapeCLITableCell(firstNonEmptyCLI(q.Status, "open")),
			escapeCLITableCell(askedBy),
			escapeCLITableCell(formatQuestionLink(q)),
			escapeCLITableCell(q.Title),
		)
	}
	return nil
}

func renderMarkdownDigestAt(w io.Writer, v ProjectDigestView, now time.Time) error {
	_, _ = fmt.Fprintf(w, "# Project Digest: %s (%s)\n\n", v.ProjectKey, firstNonEmptyCLI(v.ProjectName, v.ProjectKey))
	if v.GitBranch != "" {
		_, _ = fmt.Fprintf(w, "- **Branch**: `%s`\n\n", v.GitBranch)
	}
	if len(v.Objectives) > 0 {
		_, _ = fmt.Fprintln(w, "## Goals & Milestones")
		for _, o := range v.Objectives {
			_, _ = fmt.Fprintf(w, "- `%s` (%s, %s): %s — `%s`\n", o.Key, o.Kind, o.Status, o.Title, progressBar(o.CompletedTasks, o.TotalTasks, 8))
		}
		_, _ = fmt.Fprintln(w)
	}
	if v.OpenQuestionsCount > 0 || len(v.OpenQuestions) > 0 {
		cnt := max(v.OpenQuestionsCount, len(v.OpenQuestions))
		_, _ = fmt.Fprintf(w, "## Open Questions (%d)\n", cnt)
		for _, q := range v.OpenQuestions {
			_, _ = fmt.Fprintf(w, "- %s\n", compactQuestionLine(q))
		}
		_, _ = fmt.Fprintln(w)
	}
	if len(v.ActiveLeases) > 0 {
		_, _ = fmt.Fprintln(w, "## Active Leases")
		for _, t := range v.ActiveLeases {
			_, _ = fmt.Fprintf(w, "- %s\n", compactTaskLineAt(t, now))
		}
		_, _ = fmt.Fprintln(w)
	}
	if len(v.ReadyQueue) > 0 {
		_, _ = fmt.Fprintln(w, "## Ready Queue")
		for _, t := range v.ReadyQueue {
			_, _ = fmt.Fprintf(w, "- %s\n", compactTaskLineAt(t, now))
		}
		_, _ = fmt.Fprintln(w)
	}
	if len(v.BlockedTasks) > 0 {
		_, _ = fmt.Fprintln(w, "## Blocked Tasks")
		for _, t := range v.BlockedTasks {
			_, _ = fmt.Fprintf(w, "- %s\n", compactTaskLineAt(t, now))
		}
		_, _ = fmt.Fprintln(w)
	}
	return nil
}

func renderHuman(w io.Writer, payload any) error {
	return renderHumanAt(w, payload, time.Now().UTC())
}

func renderHumanAt(w io.Writer, payload any, now time.Time) error {
	switch v := payload.(type) {
	case WorkspaceView:
		_, err := fmt.Fprintf(w, "Workspace:   %s (%s)\nID:          %s\nLease TTL:   %ds\nDescription: %s\n",
			v.Slug, v.Name, v.ID, v.DefaultLeaseTTLSeconds, v.Description)
		return err
	case WorkspaceListResult:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "SLUG\tNAME\tDESCRIPTION")
		for _, ws := range v.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", ws.Slug, ws.Name, ws.Description)
		}
		return tw.Flush()
	case WorkspaceUseView:
		_, err := fmt.Fprintf(w, "Active workspace set to %q in %s\n", v.Workspace, v.ConfigFile)
		return err
	case ActorView:
		_, err := fmt.Fprintf(w, "Actor:   %s (%s)\nKind:    %s\nRole:    %s\nModel:   %s\n",
			v.Handle, v.DisplayName, v.Kind, v.Role, v.Model)
		return err
	case ActorListResult:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "HANDLE\tKIND\tROLE\tMODEL\tDISPLAY NAME")
		for _, a := range v.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", a.Handle, a.Kind, a.Role, a.Model, a.DisplayName)
		}
		return tw.Flush()
	case ProjectView:
		_, err := fmt.Fprintf(w, "Project:     %s (%s)\nStatus:      %s\nWorkspace:   %s\nDescription: %s\n",
			v.Key, v.Name, v.Status, v.WorkspaceID, v.Description)
		return err
	case ProjectListResult:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "KEY\tSTATUS\tNAME\tDESCRIPTION")
		for _, p := range v.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.Key, p.Status, p.Name, p.Description)
		}
		return tw.Flush()
	case DeleteProjectResultView:
		_, err := fmt.Fprintf(w, "Deleted project %s (%s); any bound sub-projects were detached non-destructively.\n",
			v.DeletedKey, v.DeletedProjectID)
		return err
	case ProjectBindingView:
		_, err := fmt.Fprintf(w, "Bound sub-project %s under %s (subpath: %s)\n",
			v.ChildKey, v.ParentKey, firstNonEmptyCLI(v.ScopeSubpath, "."))
		return err
	case []ProjectBindingView:
		return renderHumanProjectBindings(w, v)
	case UnbindSubprojectResultView:
		_, err := fmt.Fprintf(w, "Unbound sub-project %s from %s (removed=%t)\n",
			v.ChildProject, v.ParentProject, v.Removed)
		return err
	case InitResultView:
		return renderHumanInitResult(w, v)
	case WorkspaceOverviewView:
		return renderHumanWorkspaceOverview(w, v)
	case LocalProjectBinding:
		_, err := fmt.Fprintf(w, "Local Dir:   %s\nWorkspace:   %s\nProject:     %s\n",
			v.LocalDir, v.WorkspaceID, v.ProjectID)
		return err
	case []LocalProjectBinding:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "LOCAL DIRECTORY\tWORKSPACE\tPROJECT")
		for _, b := range v {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", b.LocalDir, b.WorkspaceID, b.ProjectID)
		}
		return tw.Flush()
	case UnlinkResultView:
		_, err := fmt.Fprintf(w, "Removed %d local directory binding(s): %s\n", v.Count, strings.Join(v.RemovedDirs, ", "))
		return err
	case WorkflowStateView:
		_, err := fmt.Fprintf(w, "Workflow State: %s [%s] (position %d, color %s)\n", v.Name, v.Category, v.Position, v.Color)
		return err
	case []WorkflowStateView:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "POS\tNAME\tCATEGORY\tCOLOR")
		for _, st := range v {
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", st.Position, st.Name, st.Category, st.Color)
		}
		return tw.Flush()
	case LabelView:
		_, err := fmt.Fprintf(w, "Label: #%s (%s) — %s\n", v.Name, v.Color, v.Description)
		return err
	case []LabelView:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "LABEL\tCOLOR\tDESCRIPTION")
		for _, lb := range v {
			_, _ = fmt.Fprintf(tw, "#%s\t%s\t%s\n", lb.Name, lb.Color, lb.Description)
		}
		return tw.Flush()
	case ObjectiveView:
		branchLine := ""
		if v.GitBranch != "" {
			branchLine = fmt.Sprintf("Branch:    %s\n", v.GitBranch)
		}
		_, err := fmt.Fprintf(w, "Objective: %s — %s\nKind:      %s | Status: %s | Priority: P%d\n%sProgress:  %s\nOwner:     %s | Target: %s\nSummary:   %s\n",
			v.Key, v.Title, v.Kind, v.Status, v.Priority,
			branchLine,
			progressBar(v.CompletedTasks, v.TotalTasks, 10),
			v.Owner, v.TargetDate, v.Summary)
		return err
	case ObjectiveListResult:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "KEY\tKIND\tSTATUS\tPRIO\tPROGRESS\tDUE\tOWNER\tTITLE")
		for _, o := range v.Items {
			titleCol := o.Title
			if o.GitBranch != "" {
				titleCol += " [branch=" + o.GitBranch + "]"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\tP%d\t%s\t%s\t%s\t%s\n",
				o.Key, o.Kind, o.Status, o.Priority,
				progressBar(o.CompletedTasks, o.TotalTasks, 8),
				o.TargetDate, o.Owner, titleCol)
		}
		return tw.Flush()
	case TaskView:
		return renderHumanTaskDetailAt(w, v, now)
	case TaskListResult:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "KEY\tPRIO\tSTATE\tCLAIM/ASSIGNEE\tOBJ\tTITLE")
		for _, t := range v.Items {
			actor := t.Assignee
			if t.Holder != "" {
				actor = "@" + t.Holder + " (lease)"
				if t.LeaseExpiresAt != nil && !t.LeaseExpiresAt.IsZero() {
					if rem := formatLeaseRemaining(t.LeaseExpiresAt, now); rem != "" {
						actor = "@" + t.Holder + " (" + rem + ")"
					}
				}
			}
			title := t.Title
			if t.Blocked {
				title = "[BLOCKED] " + title
			}
			if t.GitBranch != "" {
				title += " [branch=" + t.GitBranch + "]"
			}
			_, _ = fmt.Fprintf(tw, "%s\tP%d\t%s\t%s\t%s\t%s\n",
				t.Key, t.Priority, t.State, actor, t.ObjectiveKey, title)
		}
		return tw.Flush()
	case NextTaskResult:
		if v.Task == nil {
			_, err := fmt.Fprintln(w, "No unblocked ready tasks available in the active project.")
			return err
		}
		if v.Claimed {
			_, _ = fmt.Fprintln(w, "Claimed next ready task:")
		}
		return renderHumanTaskDetailAt(w, *v.Task, now)
	case CommentView:
		_, err := fmt.Fprintf(w, "[%s] %s (@%s): %s\n", v.Kind, v.ID, v.Author, v.Body)
		return err
	case CommentListResult:
		for _, c := range v.Items {
			_, _ = fmt.Fprintf(w, "- [%s] @%s (%s): %s\n", c.Kind, c.Author, c.ID, strings.TrimSpace(c.Body))
		}
		return nil
	case QuestionView:
		return renderHumanQuestionDetail(w, v)
	case QuestionListResult:
		return renderHumanQuestionList(w, v)
	case DeleteQuestionResultView:
		_, err := fmt.Fprintf(w, "Deleted question %s (%s).\n",
			firstNonEmptyCLI(v.DeletedKey, v.DeletedQuestionID), v.DeletedQuestionID)
		return err
	case ProjectDigestView:
		return renderHumanDigestAt(w, v, now)
	case BoardView:
		return renderHumanBoardAt(w, v, now)
	case SearchView:
		return renderHumanSearch(w, v)
	default:
		return renderHumanAdminAndSystem(w, payload)
	}
}

func renderHumanSearch(w io.Writer, v SearchView) error {
	if v.Scope == "sdk" {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "METHOD\tSIGNATURE\tSUMMARY")
		for _, m := range v.SDKMethods {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", m.Name, m.Signature, m.Summary)
		}
		return tw.Flush()
	}
	if len(v.Goals) == 0 && len(v.Questions) == 0 && len(v.Tasks) == 0 {
		if v.ActiveBranch != "" {
			_, err := fmt.Fprintf(w, "No matches found for query %q on branch %s (pass --all-branches for all).\n", v.Query, v.ActiveBranch)
			return err
		}
		_, err := fmt.Fprintf(w, "No matches found for query %q.\n", v.Query)
		return err
	}
	if v.ActiveBranch != "" {
		_, _ = fmt.Fprintf(w, "Branch: %s (pass --all-branches for all)\n", v.ActiveBranch)
	}
	if len(v.Goals) > 0 {
		_, _ = fmt.Fprintf(w, "Goals (%d):\n", len(v.Goals))
		if err := renderHuman(w, ObjectiveListResult{Items: v.Goals}); err != nil {
			return err
		}
		if len(v.Questions) > 0 || len(v.Tasks) > 0 {
			_, _ = fmt.Fprintln(w)
		}
	}
	if len(v.Questions) > 0 {
		_, _ = fmt.Fprintf(w, "Questions (%d):\n", len(v.Questions))
		if err := renderHuman(w, QuestionListResult{Items: v.Questions}); err != nil {
			return err
		}
		if len(v.Tasks) > 0 {
			_, _ = fmt.Fprintln(w)
		}
	}
	if len(v.Tasks) > 0 {
		_, _ = fmt.Fprintf(w, "Tasks (%d):\n", len(v.Tasks))
		return renderHuman(w, TaskListResult{Items: v.Tasks})
	}
	return nil
}

func renderHumanTaskDetailAt(w io.Writer, v TaskView, now time.Time) error {
	_, _ = fmt.Fprintf(w, "Task:        %s — %s\nState:       %s | Priority: P%d\n", v.Key, v.Title, v.State, v.Priority)
	if v.ExternalID != "" {
		_, _ = fmt.Fprintf(w, "External ID: %s\n", v.ExternalID)
	}
	if v.GitBranch != "" {
		_, _ = fmt.Fprintf(w, "Branch:      %s\n", v.GitBranch)
	}
	if v.ObjectiveKey != "" || v.ParentKey != "" {
		_, _ = fmt.Fprintf(w, "Hierarchy:   objective=%s parent=%s\n", v.ObjectiveKey, v.ParentKey)
	}
	if v.Lease != nil {
		_, _ = fmt.Fprintf(w, "Active Lease: @%s (expires %s)\n", v.Lease.Holder, v.Lease.ExpiresAt.Format("15:04:05Z"))
	} else if v.Assignee != "" {
		_, _ = fmt.Fprintf(w, "Assignee:    %s\n", v.Assignee)
	}
	if len(v.Labels) > 0 {
		_, _ = fmt.Fprintf(w, "Labels:      %s\n", strings.Join(v.Labels, ", "))
	}
	if v.Blocked {
		_, _ = fmt.Fprintf(w, "Blocked By:  %s (%s)\n", strings.Join(v.BlockedBy, ", "), v.BlockerReason)
	}
	if v.Acceptance != "" {
		_, _ = fmt.Fprintf(w, "Acceptance:  %s\n", v.Acceptance)
	}
	if v.Description != "" {
		_, _ = fmt.Fprintf(w, "Description: %s\n", v.Description)
	}
	if len(v.Subtasks) > 0 {
		_, _ = fmt.Fprintln(w, "Subtasks:")
		for _, st := range v.Subtasks {
			_, _ = fmt.Fprintf(w, "  - %s\n", compactTaskLineAt(st, now))
		}
	}
	if len(v.Questions) > 0 {
		_, _ = fmt.Fprintln(w, "Questions:")
		for _, q := range v.Questions {
			status := strings.ToUpper(firstNonEmptyCLI(q.Status, "open"))
			key := firstNonEmptyCLI(q.Key, q.ID, "-")
			_, _ = fmt.Fprintf(w, "  - [%s] %s — %s\n", status, key, q.Title)
			if strings.EqualFold(q.Status, "answered") && strings.TrimSpace(q.Answer) != "" {
				_, _ = fmt.Fprintf(w, "    Answer: %s\n", strings.TrimSpace(q.Answer))
			} else if strings.EqualFold(q.Status, "submitted") && strings.TrimSpace(q.SubmittedNote) != "" {
				_, _ = fmt.Fprintf(w, "    Submitted: %s\n", strings.TrimSpace(q.SubmittedNote))
			}
		}
	}
	if len(v.Comments) > 0 {
		_, _ = fmt.Fprintln(w, "Comments:")
		for _, c := range v.Comments {
			_, _ = fmt.Fprintf(w, "  - [%s] @%s: %s\n", c.Kind, c.Author, strings.TrimSpace(c.Body))
		}
	}
	return nil
}

func renderHumanQuestionDetail(w io.Writer, v QuestionView) error {
	key := firstNonEmptyCLI(v.Key, v.ID, "-")
	status := strings.ToUpper(firstNonEmptyCLI(v.Status, "open"))
	_, _ = fmt.Fprintf(w, "Question:    %s — %s\nStatus:      [%s] | Priority: P%d\n", key, v.Title, status, v.Priority)
	if v.ObjectiveKey != "" || v.TaskKey != "" || len(v.TaskKeys) > 0 {
		taskDisp := firstNonEmptyCLI(v.TaskKey, "-")
		if len(v.TaskKeys) > 0 {
			taskDisp = strings.Join(v.TaskKeys, ", ")
		}
		_, _ = fmt.Fprintf(w, "Links:       objective=%s tasks=%s\n",
			firstNonEmptyCLI(v.ObjectiveKey, "-"), taskDisp)
	}
	if v.AnswerMode == "single_select" || v.AnswerMode == "multi_select" {
		_, _ = fmt.Fprintf(w, "Mode:        %s (allow_custom=%t)\n", v.AnswerMode, v.AllowCustomAnswer)
	}
	if v.GitBranch != "" {
		_, _ = fmt.Fprintf(w, "Branch:      %s\n", v.GitBranch)
	}
	if v.AskedBy != "" {
		_, _ = fmt.Fprintf(w, "Asked By:    @%s\n", v.AskedBy)
	}
	if (v.SubmittedAt != nil && !v.SubmittedAt.IsZero()) || strings.TrimSpace(v.SubmittedNote) != "" {
		var parts []string
		if v.SubmittedAt != nil && !v.SubmittedAt.IsZero() {
			parts = append(parts, v.SubmittedAt.UTC().Format("2006-01-02 15:04:05Z"))
		}
		if note := strings.TrimSpace(v.SubmittedNote); note != "" {
			if len(parts) > 0 {
				parts = append(parts, "("+note+")")
			} else {
				parts = append(parts, note)
			}
		}
		_, _ = fmt.Fprintf(w, "Submitted:   %s\n", strings.Join(parts, " "))
	}
	if v.AnsweredBy != "" || (v.AnsweredAt != nil && !v.AnsweredAt.IsZero()) {
		var parts []string
		if v.AnsweredBy != "" {
			parts = append(parts, "@"+v.AnsweredBy)
		}
		if v.AnsweredAt != nil && !v.AnsweredAt.IsZero() {
			parts = append(parts, v.AnsweredAt.UTC().Format("2006-01-02 15:04:05Z"))
		}
		_, _ = fmt.Fprintf(w, "Resolved:    %s\n", strings.Join(parts, " at "))
	}
	if strings.TrimSpace(v.Context) != "" {
		_, _ = fmt.Fprintf(w, "Context:     %s\n", strings.TrimSpace(v.Context))
	}
	if len(v.Options) > 0 {
		_, _ = fmt.Fprintln(w, "Options:")
		sel := make(map[string]struct{}, len(v.SelectedOptionIDs))
		for _, id := range v.SelectedOptionIDs {
			sel[strings.ToLower(strings.TrimSpace(id))] = struct{}{}
		}
		for _, opt := range v.Options {
			_, checked := sel[strings.ToLower(strings.TrimSpace(opt.ID))]
			box := "( )"
			if v.AnswerMode == "multi_select" {
				box = "[ ]"
				if checked {
					box = "[x]"
				}
			} else if checked {
				box = "(x)"
			}
			rec := ""
			if opt.Recommended {
				rec = " (recommended)"
			}
			desc := ""
			if strings.TrimSpace(opt.Description) != "" {
				desc = " — " + strings.TrimSpace(opt.Description)
			}
			_, _ = fmt.Fprintf(w, "  %s %s: %s%s%s\n", box, opt.ID, opt.Label, rec, desc)
		}
	}
	if strings.TrimSpace(v.Answer) != "" {
		_, _ = fmt.Fprintf(w, "Answer:      %s\n", strings.TrimSpace(v.Answer))
	}
	if strings.TrimSpace(v.ExternalCommentID) != "" {
		link := firstNonEmptyCLI(v.ExternalCommentURL, v.ExternalTaskID, v.ExternalCommentID)
		syncInfo := ""
		if v.ExternalLastSyncedAt != nil && !v.ExternalLastSyncedAt.IsZero() {
			syncInfo = " (last synced " + v.ExternalLastSyncedAt.UTC().Format("2006-01-02 15:04:05Z") + ")"
		}
		_, _ = fmt.Fprintf(w, "External:    %s %s%s\n", firstNonEmptyCLI(v.ExternalProvider, "clickup"), link, syncInfo)
		if len(v.ExternalReplies) > 0 {
			_, _ = fmt.Fprintln(w, "External Discussion:")
			for _, r := range v.ExternalReplies {
				role := "Client"
				if r.IsSelf {
					role = "You"
				}
				author := firstNonEmptyCLI(r.AuthorName, "Unknown")
				ts := ""
				if !r.CreatedAt.IsZero() {
					ts = " " + r.CreatedAt.UTC().Format("2006-01-02 15:04Z")
				}
				_, _ = fmt.Fprintf(w, "  - [%s] %s%s: %s\n", role, author, ts, strings.TrimSpace(r.Body))
			}
		}
	}
	return nil
}

func renderHumanQuestionList(w io.Writer, v QuestionListResult) error {
	if len(v.Items) == 0 {
		_, err := fmt.Fprintln(w, "No questions found.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KEY\tPRIO\tSTATUS\tASKED BY\tLINK\tTITLE")
	for _, q := range v.Items {
		askedBy := "-"
		if q.AskedBy != "" {
			askedBy = "@" + q.AskedBy
		}
		_, _ = fmt.Fprintf(tw, "%s\tP%d\t%s\t%s\t%s\t%s\n",
			firstNonEmptyCLI(q.Key, q.ID, "-"),
			q.Priority,
			strings.ToUpper(firstNonEmptyCLI(q.Status, "open")),
			askedBy,
			formatQuestionLink(q),
			q.Title,
		)
	}
	return tw.Flush()
}

func renderHumanDigestAt(w io.Writer, v ProjectDigestView, now time.Time) error {
	_, _ = fmt.Fprintf(w, "Project Digest: %s (%s)\n", v.ProjectKey, v.ProjectName)
	if v.GitBranch != "" {
		_, _ = fmt.Fprintf(w, "Branch: %s\n", v.GitBranch)
	}
	if len(v.Objectives) > 0 {
		_, _ = fmt.Fprintln(w, "\nGoals & Milestones:")
		for _, o := range v.Objectives {
			_, _ = fmt.Fprintf(w, "  %s  %-10s  %s  %s\n",
				o.Key, o.Kind, progressBar(o.CompletedTasks, o.TotalTasks, 8), o.Title)
		}
	}
	if v.OpenQuestionsCount > 0 || len(v.OpenQuestions) > 0 {
		cnt := max(v.OpenQuestionsCount, len(v.OpenQuestions))
		_, _ = fmt.Fprintf(w, "\nOpen Questions (%d):\n", cnt)
		for _, q := range v.OpenQuestions {
			_, _ = fmt.Fprintf(w, "  %s\n", compactQuestionLine(q))
		}
	}
	if len(v.ActiveLeases) > 0 {
		_, _ = fmt.Fprintln(w, "\nActive Agent/Human Leases:")
		for _, t := range v.ActiveLeases {
			_, _ = fmt.Fprintf(w, "  %s\n", compactTaskLineAt(t, now))
		}
	}
	if len(v.ReadyQueue) > 0 {
		_, _ = fmt.Fprintln(w, "\nReady Queue:")
		for _, t := range v.ReadyQueue {
			_, _ = fmt.Fprintf(w, "  %s\n", compactTaskLineAt(t, now))
		}
	}
	if len(v.BlockedTasks) > 0 {
		_, _ = fmt.Fprintln(w, "\nBlocked Tasks:")
		for _, t := range v.BlockedTasks {
			_, _ = fmt.Fprintf(w, "  %s\n", compactTaskLineAt(t, now))
		}
	}
	return nil
}

func renderHumanBoardAt(w io.Writer, v BoardView, now time.Time) error {
	_, _ = fmt.Fprintf(w, "=== PROJECT BOARD: %s — %s [%s] ===\n", v.Project.Key, v.Project.Name, v.Project.Status)
	if len(v.ParentKeys) > 0 {
		_, _ = fmt.Fprintf(w, "Parent Project: %s (subpath: %s)\n",
			strings.Join(v.ParentKeys, ", "), firstNonEmptyCLI(v.ScopeSubpath, "."))
	}
	if v.ActiveBranch != "" {
		if v.TotalUnfilteredTasks > 0 {
			_, _ = fmt.Fprintf(w, "Branch: %s (%d/%d tasks — pass --all-branches for all)\n",
				v.ActiveBranch, v.TotalTasks, v.TotalUnfilteredTasks)
		} else {
			_, _ = fmt.Fprintf(w, "Branch: %s (pass --all-branches for all)\n", v.ActiveBranch)
		}
	}
	sc := v.StateCounts
	archSuffix := ""
	if sc.Archived > 0 {
		archSuffix = fmt.Sprintf(" | Archived: %d", sc.Archived)
	}
	if sc.Total > 0 || sc.Archived > 0 {
		_, _ = fmt.Fprintf(w, "Tasks: %d | Backlog: %d | Planned: %d | Progress: %d | Review: %d | Blocked: %d | Done: %d | Active Leases: %d%s\n",
			sc.Total, sc.Backlog, sc.Planned, sc.InProgress, sc.InReview, sc.Blocked, sc.Done, sc.ActiveClaims, archSuffix)
	} else {
		_, _ = fmt.Fprintf(w, "Tasks: %d | Active Leases: %d | Blocked: %d\n", v.TotalTasks, v.ActiveClaims, v.BlockedCount)
	}
	if v.OrphanIssuesCount > 0 {
		_, _ = fmt.Fprintln(w, tuiWarnStyle.Render(fmt.Sprintf("⚠ Warning: %d orphan or missing Markdown resource(s) detected in ~/.flowsk — run 'flowsk prune' to clean up.", v.OrphanIssuesCount)))
	}

	if len(v.Worktrees) > 0 {
		_, _ = fmt.Fprintln(w, "\n--- Local Checkouts & Git Worktrees ---")
		wtw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(wtw, "BRANCH\tLATEST COMMIT\tPATH")
		for _, wt := range v.Worktrees {
			br := wt.Branch
			if br == "" {
				br = "-"
			}
			commitCol := "-"
			if wt.ShortSHA != "" {
				commitCol = fmt.Sprintf("%s %s", wt.ShortSHA, truncateText(singleLine(wt.Subject), 48))
				if wt.RelativeTime != "" {
					commitCol += " (" + wt.RelativeTime + ")"
				}
			}
			_, _ = fmt.Fprintf(wtw, "%s\t%s\t%s\n", br, commitCol, wt.Path)
		}
		_ = wtw.Flush()
	}

	if len(v.Subprojects) > 0 {
		_, _ = fmt.Fprintln(w, "\n--- Sub-Projects (Separate Task Scope) ---")
		stw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(stw, "SUBPROJECT\tSUBPATH\tTOTAL\tBACKLOG\tPLANNED\tPROGRESS\tREVIEW\tBLOCKED\tDONE\tLATEST SUBPATH COMMIT")
		for _, sub := range v.Subprojects {
			rc := sub.Counts
			commitStr := "-"
			if len(sub.Worktrees) > 0 {
				commitStr = formatWorktreeCommitShort(sub.Worktrees[0])
			}
			_, _ = fmt.Fprintf(stw, "%s (%s)\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n",
				sub.Project.Key, sub.Project.Name, firstNonEmptyCLI(sub.ScopeSubpath, "."),
				rc.Total, rc.Backlog, rc.Planned, rc.InProgress, rc.InReview, rc.Blocked, rc.Done, commitStr)
		}
		_ = stw.Flush()
	}

	if len(v.Objectives) > 0 {
		_, _ = fmt.Fprintln(w, "\n--- Strategic Goals, Milestones & Cycles ---")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "KEY\tKIND\tSTATUS\tPROGRESS\tTITLE")
		for _, o := range v.Objectives {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				o.Key, o.Kind, o.Status, progressBar(o.CompletedTasks, o.TotalTasks, 10), o.Title)
		}
		_ = tw.Flush()
	}

	_, _ = fmt.Fprintln(w, "\n--- Workflow Columns ---")
	for _, col := range v.Columns {
		if col.TotalCount == 0 {
			continue
		}
		_, _ = fmt.Fprintf(w, "\n[%s] (%d)\n", col.State, col.TotalCount)
		for _, t := range col.Tasks {
			_, _ = fmt.Fprintf(w, "  • %s\n", compactTaskLineAt(t, now))
		}
		if col.OmittedCount > 0 {
			_, _ = fmt.Fprintf(w, "  ... +%d more in %s\n", col.OmittedCount, col.State)
		}
	}
	return nil
}

func renderHumanAdminAndSystem(w io.Writer, payload any) error {
	switch v := payload.(type) {
	case ExecuteScriptResult:
		mode := "COMMITTED"
		if v.DryRun {
			mode = "DRY-RUN (rolled back)"
		}
		_, _ = fmt.Fprintf(w, "Flowsk Code Mode [%s] — %d mutation(s)\n", mode, v.AppliedCount)
		if strings.TrimSpace(v.FormattedSummary) != "" {
			_, _ = io.WriteString(w, ensureTrailingNewline(v.FormattedSummary))
		}
		return nil
	case LanguageGuideView:
		if v.WrittenToPath != "" {
			_, err := fmt.Fprintf(w, "Exported Flowsk Code Mode (%s) guide to %s\n", v.Section, v.WrittenToPath)
			return err
		}
		_, err := io.WriteString(w, ensureTrailingNewline(v.Markdown))
		return err
	case AuditEventView:
		_, err := fmt.Fprintf(w, "Audit Event: %s\nAction:      %s\nEntity:      %s (%s)\nActor:       %s\nSummary:     %s\n",
			v.ID, v.Action, v.EntityType, v.EntityID, v.Actor, v.Summary)
		return err
	case AuditEventListResult:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tACTION\tENTITY\tACTOR\tSUMMARY")
		for _, ev := range v.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s:%s\t%s\t%s\n",
				ev.ID, ev.Action, ev.EntityType, ev.EntityID, ev.Actor, ev.Summary)
		}
		return tw.Flush()
	case MigrationResult:
		_, err := fmt.Fprintf(w, "Database migrate %s (%s): version=%d applied=%d\n",
			v.Direction, v.Driver, v.CurrentVersion, v.AppliedCount)
		return err
	case []MigrationStatusEntry:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "VERSION\tAPPLIED\tNAME")
		for _, m := range v {
			_, _ = fmt.Fprintf(tw, "%d\t%t\t%s\n", m.Version, m.Applied, m.Name)
		}
		return tw.Flush()
	case DBPingView:
		_, err := fmt.Fprintf(w, "Database ping %s: driver=%s latency=%dms\n", v.Status, v.Driver, v.LatencyMS)
		return err
	case SnapshotView:
		_, err := fmt.Fprintf(w, "Snapshot: %s\nFile:     %s\nSize:     %d bytes\nSHA-256:  %s\nCreated:  %s\n",
			v.ID, firstNonEmptyCLI(v.FilePath, v.Filename), v.SizeBytes, v.ChecksumSHA256, v.CreatedAt.UTC().Format(time.RFC3339))
		return err
	case SnapshotListResult:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintln(w, "No snapshots found.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tSIZE\tSHA256\tCREATED")
		for _, s := range v.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n",
				s.ID, s.SizeBytes, s.ChecksumSHA256[:min(len(s.ChecksumSHA256), 12)], s.CreatedAt.UTC().Format(time.RFC3339))
		}
		return tw.Flush()
	case SnapshotVerifyView:
		_, err := fmt.Fprintf(w, "Snapshot Verify: %s (valid=%t)\nChecksum Match:  %t (actual=%s, expected=%s)\nIntegrity Check: %t\nSize:            %d bytes\n",
			v.ID, v.Valid, v.ChecksumMatch, v.ActualSHA256, firstNonEmptyCLI(v.ExpectedSHA256, "-"), v.IntegrityOK, v.SizeBytes)
		return err
	case SnapshotRestoreView:
		_, err := fmt.Fprintf(w, "Restored Snapshot:  %s\nTarget Database:    %s\nPre-Restore Backup: %s\nSize:               %d bytes\nSHA-256:            %s\n",
			v.RestoredID, v.TargetPath, firstNonEmptyCLI(v.PreRestoreBackupID, "-"), v.SizeBytes, v.ChecksumSHA256)
		return err
	case SnapshotPruneView:
		_, err := fmt.Fprintf(w, "Pruned snapshots: removed=%d kept=%d\n", v.Removed, v.Kept)
		return err
	case ConfigPathsView:
		_, err := fmt.Fprintf(w, "Config Dir:       %s\nConfig File:      %s\nLocal Paths File: %s\nLocal SQLite DB:  %s\n",
			v.ConfigDir, v.ConfigFile, v.LocalPathsFile, v.LocalDBFile)
		return err
	case ConfigShowView:
		_, err := fmt.Fprintf(w, "Mode:             %s\nProfile:          %s\nInstance ID:      %s\nConfig File:      %s\nLocal Paths File: %s\nLocal SQLite DB:  %s\nServer URL:       %s\nAuth Token:       %s\nWorkspace:        %s\nProject:          %s\nActor:            %s\nFormat:           %s\nMax Tokens:       %d\n",
			v.Mode, firstNonEmptyCLI(v.Profile, "(default)"), firstNonEmptyCLI(v.InstanceID, "-"), v.ConfigFile, v.LocalPathsFile, v.DBPath, v.ServerURL, v.AuthToken, v.Workspace, v.Project, v.Actor, v.Format, v.MaxTokens)
		return err
	case ConfigInitView:
		_, err := fmt.Fprintf(w, "Initialized Flowsk user configuration:\n  Config File:      %s\n  Local Paths File: %s\n",
			v.ConfigFile, v.LocalPathsFile)
		return err
	case ConfigProfileView:
		return renderHumanConfigProfile(w, v)
	case ConfigProfileListView:
		return renderHumanConfigProfileList(w, v)
	case MCPToolsView:
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "TOOL\tREAD-ONLY\tIDEMPOTENT\tTITLE")
		for _, t := range v.Tools {
			_, _ = fmt.Fprintf(tw, "%s\t%t\t%t\t%s\n", t.Name, t.ReadOnly, t.Idempotent, t.Title)
		}
		_ = tw.Flush()
		if v.IncludeSchema {
			for _, t := range v.Tools {
				raw, _ := json.MarshalIndent(t.InputSchema, "  ", "  ")
				_, _ = fmt.Fprintf(w, "\nSchema (%s):\n  %s\n", t.Name, raw)
			}
		}
		return nil
	case MCPGuideView:
		for _, s := range v.Snippets {
			_, _ = fmt.Fprintf(w, "=== MCP Onboarding: %s (%s) ===\n%s\n\nAgent Prompt Hint:\n  %s\n\n",
				s.Client, s.ConfigPathHint, strings.TrimSpace(s.ConfigSnippet), s.SystemPrompt)
		}
		return nil
	case MarkdownDocView:
		switch v.Action {
		case "get":
			if !v.HasMarkdownDoc {
				_, err := fmt.Fprintf(w, "No Markdown document stored for %s %s.\n", v.EntityKind, v.EntityKey)
				return err
			}
			_, err := io.WriteString(w, ensureTrailingNewline(v.Markdown))
			return err
		case "delete":
			_, err := fmt.Fprintf(w, "Deleted Markdown document for %s %s.\n", v.EntityKind, v.EntityKey)
			return err
		default:
			_, err := fmt.Fprintf(w, "Saved Markdown document for %s %s (%d bytes).\n", v.EntityKind, v.EntityKey, len(v.Markdown))
			return err
		}
	case BlueprintBundleView:
		return renderBlueprintBundleMarkdown(w, v)
	case PurgeArchivedView:
		if v.DeletedTaskCount == 0 {
			_, err := fmt.Fprintln(w, "No archived tasks to purge.")
			return err
		}
		_, err := fmt.Fprintf(w, "Permanently purged %d archived task(s) and %d .md resource(s): %s\n",
			v.DeletedTaskCount, v.DeletedMarkdownCount, strings.Join(v.DeletedTaskKeys, ", "))
		return err
	case OrphanReportView:
		if v.TotalIssues == 0 {
			_, err := fmt.Fprintln(w, "No orphan .md files or broken database references found.")
			return err
		}
		_, _ = fmt.Fprintln(w, tuiWarnStyle.Render(fmt.Sprintf("Detected %d resource issue(s) (orphan task .md=%d, missing task .md=%d, orphan project .md=%d, missing project .md=%d):",
			v.TotalIssues, v.OrphanTaskFilesCount, v.MissingTaskFilesCount, v.OrphanProjectFilesCount, v.MissingProjectFilesCount)))
		for _, line := range v.IssueSummaries {
			_, _ = fmt.Fprintf(w, "  - %s\n", line)
		}
		return nil
	case PruneResultView:
		mode := "Pruned"
		if v.DryRun {
			mode = "Dry-run matched"
		}
		if v.TotalCleaned == 0 {
			_, err := fmt.Fprintln(w, "Workspace resources are clean — zero orphan .md files or broken references.")
			return err
		}
		_, _ = fmt.Fprintf(w, "%s %d item(s) (task .md=%d, task refs=%d, project .md=%d, project refs=%d):\n",
			mode, v.TotalCleaned, v.RemovedTaskFilesCount, v.ClearedTaskRefsCount, v.RemovedProjectFilesCount, v.ClearedProjectRefsCount)
		for _, line := range v.CleanedSummaries {
			_, _ = fmt.Fprintf(w, "  - %s\n", line)
		}
		return nil
	case InstallSkillView:
		return renderHumanInstallSkill(w, v)
	case UninstallSkillView:
		return renderHumanUninstallSkill(w, v)
	case DoctorReportView:
		return renderHumanDoctorReport(w, v)
	case UpdateCheckView:
		return renderHumanUpdateCheck(w, v)
	case DockerImageTagView:
		return renderHumanDockerImageList(w, DockerImageListView{
			Image:  v.Image,
			Status: "ok",
			Items:  []DockerImageTagView{v},
		})
	case DockerImageListView:
		return renderHumanDockerImageList(w, v)
	case DockerInstallView:
		return renderHumanDockerInstall(w, v)
	case DockerStatusItemView:
		return renderHumanDockerStatusList(w, DockerStatusListView{
			Items: []DockerStatusItemView{v},
		})
	case DockerStatusListView:
		return renderHumanDockerStatusList(w, v)
	case DockerActionView:
		return renderHumanDockerAction(w, v)
	case SyncStatusView:
		return renderHumanSyncStatus(w, v)
	case SyncDiffView:
		return renderHumanSyncDiff(w, v)
	case SyncImportView:
		return renderHumanSyncImport(w, v)
	case IntegrationConnectionView:
		return renderHumanIntegrationConnection(w, v)
	case IntegrationConnectionsListView:
		return renderHumanIntegrationConnectionsList(w, v)
	case IntegrationDeleteConnectionView:
		_, err := fmt.Fprintf(w, "Deleted %s connection %s (deleted=%t)\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug), firstNonEmptyCLI(v.ConnectionID, "-"), v.Deleted)
		return err
	case IntegrationSyncRepliesView:
		_, err := fmt.Fprintf(w, "ClickUp Reply Sync: checked=%d updated=%d new_replies=%d\n",
			v.CheckedCount, v.UpdatedCount, v.NewRepliesCount)
		return err
	case IntegrationTestView:
		return renderHumanIntegrationTest(w, v)
	case IntegrationHierarchyView:
		return renderHumanIntegrationHierarchy(w, v)
	case IntegrationBindingView:
		return renderHumanIntegrationBinding(w, v)
	case IntegrationUnbindView:
		_, err := fmt.Fprintf(w, "Detached %s binding %s (list=%s removed=%t)\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			firstNonEmptyCLI(v.BindingID, "-"),
			firstNonEmptyCLI(v.ExternalListID, "-"),
			v.Removed,
		)
		return err
	case IntegrationStatusView:
		return renderHumanIntegrationStatus(w, v)
	case IntegrationTriggerSyncView:
		return renderHumanIntegrationTriggerSync(w, v)
	case WebhookConfigView:
		_, err := fmt.Fprintf(w, "Project:       %s\nSigning Token: %s\nUpdated:       %s\n",
			v.ProjectID, v.SigningToken, formatHumanTime(v.UpdatedAt))
		return err
	case WebhookEventView:
		return renderHumanWebhookEvents(w, []WebhookEventView{v})
	case []WebhookEventView:
		return renderHumanWebhookEvents(w, v)
	case WebhookView:
		return renderHumanWebhookDetail(w, v)
	case []WebhookView:
		return renderHumanWebhooks(w, v)
	case WebhookDeliveryView:
		return renderHumanWebhookDeliveries(w, []WebhookDeliveryView{v})
	case []WebhookDeliveryView:
		return renderHumanWebhookDeliveries(w, v)
	case WebhookTestResultView:
		_, err := fmt.Fprintf(
			w,
			"Webhook Test:  %s\nDelivery ID:   %s\nWebhook ID:    %s\nHTTP Status:   %d\nLatency:       %dms\nError:         %s\nResponse:      %s\n",
			strings.ToUpper(firstNonEmptyCLI(v.Delivery.Status, "unknown")),
			v.Delivery.ID,
			v.Webhook.ID,
			v.Delivery.HTTPStatus,
			v.Delivery.DurationMS,
			firstNonEmptyCLI(singleLine(v.Delivery.ErrorMessage), "-"),
			firstNonEmptyCLI(singleLine(v.Delivery.ResponseExcerpt), "-"),
		)
		return err
	default:
		return renderJSON(w, payload)
	}
}

func formatCompactTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func formatHumanTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func renderHumanWebhookEvents(w io.Writer, items []WebhookEventView) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, "No webhook events registered.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "EVENT\tCATEGORY\tFEATURED\tDESCRIPTION")
	for _, ev := range items {
		featured := "no"
		if ev.Featured {
			featured = "yes"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
			ev.EventType, ev.Category, featured, singleLine(ev.Description))
	}
	return tw.Flush()
}

func renderHumanWebhookDetail(w io.Writer, v WebhookView) error {
	_, err := fmt.Fprintf(
		w,
		"ID:          %s\nName:        %s\nProject:     %s\nTarget URL:  %s\nEnabled:     %t\nEvents:      %s\nLast Status: %s (HTTP %d)\nLast Error:  %s\nUpdated:     %s\n",
		v.ID,
		firstNonEmptyCLI(v.Name, "-"),
		v.ProjectID,
		v.TargetURL,
		v.Enabled,
		strings.Join(v.Events, ", "),
		firstNonEmptyCLI(v.LastDeliveryStatus, "idle"),
		v.LastHTTPStatus,
		firstNonEmptyCLI(singleLine(v.LastError), "-"),
		formatHumanTime(v.UpdatedAt),
	)
	return err
}

func renderHumanWebhooks(w io.Writer, items []WebhookView) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, "No webhooks configured for this scope.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tENABLED\tSTATUS\tHTTP\tEVENTS\tNAME\tTARGET URL")
	for _, wh := range items {
		_, _ = fmt.Fprintf(tw, "%s\t%t\t%s\t%d\t%s\t%s\t%s\n",
			wh.ID,
			wh.Enabled,
			firstNonEmptyCLI(wh.LastDeliveryStatus, "idle"),
			wh.LastHTTPStatus,
			strings.Join(wh.Events, ","),
			singleLine(firstNonEmptyCLI(wh.Name, "-")),
			wh.TargetURL,
		)
	}
	return tw.Flush()
}

func renderHumanWebhookDeliveries(w io.Writer, items []WebhookDeliveryView) error {
	if len(items) == 0 {
		_, err := fmt.Fprintln(w, "No webhook deliveries recorded yet.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tEVENT\tSTATUS\tHTTP\tATTEMPTS\tLATENCY\tCREATED\tERROR")
	for _, d := range items {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d/%d\t%dms\t%s\t%s\n",
			d.ID,
			d.EventType,
			d.Status,
			d.HTTPStatus,
			d.AttemptCount,
			d.MaxAttempts,
			d.DurationMS,
			formatHumanTime(d.CreatedAt),
			firstNonEmptyCLI(singleLine(d.ErrorMessage), "-"),
		)
	}
	return tw.Flush()
}

func shortConfigInstanceID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "-"
	}
	return trimmed[:min(len(trimmed), 12)]
}

func configProfileTarget(v ConfigProfileView) string {
	return firstNonEmptyCLI(v.ServerURL, v.DBPath, "-")
}

func configProfileAuthDisplay(v ConfigProfileView, emptyLabel string) string {
	if !v.HasAuth {
		return emptyLabel
	}
	return firstNonEmptyCLI(v.AuthToken, "***REDACTED***")
}

func renderHumanConfigProfile(w io.Writer, v ConfigProfileView) error {
	title := firstNonEmptyCLI(v.Name, "(default)")
	activeLabel := ""
	if v.Active {
		activeLabel = " [active]"
	}
	actionPrefix := ""
	if v.Action != "" {
		actionPrefix = fmt.Sprintf(" (%s)", v.Action)
	}
	_, err := fmt.Fprintf(
		w,
		"Profile:     %s%s%s\nKind:        %s\nInstance ID: %s\nTarget:      %s\nAuth Token:  %s\nWorkspace:   %s\nProject:     %s\nActor:       %s\nFormat:      %s\nMax Tokens:  %d\nConfig File: %s\n",
		title,
		activeLabel,
		actionPrefix,
		firstNonEmptyCLI(v.Kind, "local"),
		firstNonEmptyCLI(v.InstanceID, "-"),
		configProfileTarget(v),
		configProfileAuthDisplay(v, "(none)"),
		firstNonEmptyCLI(v.Workspace, "-"),
		firstNonEmptyCLI(v.Project, "-"),
		firstNonEmptyCLI(v.Actor, "-"),
		firstNonEmptyCLI(v.Format, "-"),
		v.MaxTokens,
		firstNonEmptyCLI(v.ConfigFile, "-"),
	)
	return err
}

func renderHumanConfigProfileList(w io.Writer, v ConfigProfileListView) error {
	if len(v.Items) == 0 {
		_, err := fmt.Fprintf(w, "No named profiles registered in %s (using default local mode).\n", v.ConfigFile)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ACTIVE\tNAME\tKIND\tENDPOINT / DB PATH\tINSTANCE ID\tAUTH\tWORKSPACE")
	for _, p := range v.Items {
		marker := ""
		if p.Active {
			marker = "*"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			marker,
			p.Name,
			firstNonEmptyCLI(p.Kind, "local"),
			configProfileTarget(p),
			shortConfigInstanceID(p.InstanceID),
			configProfileAuthDisplay(p, "-"),
			firstNonEmptyCLI(p.Workspace, "-"),
		)
	}
	return tw.Flush()
}

func renderMarkdownConfigProfile(w io.Writer, v ConfigProfileView) error {
	_, _ = fmt.Fprintf(w, "## Profile: `%s`\n\n", escapeCLITableCell(firstNonEmptyCLI(v.Name, "default")))
	if v.Action != "" {
		_, _ = fmt.Fprintf(w, "- **Action**: `%s`\n", escapeCLITableCell(v.Action))
	}
	_, _ = fmt.Fprintf(w, "- **Kind**: `%s` | **Active**: `%t`\n", escapeCLITableCell(firstNonEmptyCLI(v.Kind, "local")), v.Active)
	_, _ = fmt.Fprintf(w, "- **Target**: `%s`\n", escapeCLITableCell(configProfileTarget(v)))
	_, _ = fmt.Fprintf(w, "- **Instance ID**: `%s`\n", escapeCLITableCell(firstNonEmptyCLI(v.InstanceID, "-")))
	_, _ = fmt.Fprintf(w, "- **Auth**: `%s`\n", escapeCLITableCell(configProfileAuthDisplay(v, "-")))
	_, _ = fmt.Fprintf(w, "- **Workspace**: `%s` | **Project**: `%s` | **Actor**: `%s`\n",
		escapeCLITableCell(firstNonEmptyCLI(v.Workspace, "-")),
		escapeCLITableCell(firstNonEmptyCLI(v.Project, "-")),
		escapeCLITableCell(firstNonEmptyCLI(v.Actor, "-")),
	)
	if v.ConfigFile != "" {
		_, _ = fmt.Fprintf(w, "- **Config File**: `%s`\n", escapeCLITableCell(v.ConfigFile))
	}
	return nil
}

func renderMarkdownConfigProfileList(w io.Writer, v ConfigProfileListView) error {
	if len(v.Items) == 0 {
		_, err := fmt.Fprintln(w, "_No profiles registered._")
		return err
	}
	_, _ = fmt.Fprintln(w, "## Profiles\n\n| Active | Name | Kind | Target | Instance ID | Auth | Workspace |")
	_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- | :--- | :--- | :--- | :--- |")
	for _, p := range v.Items {
		marker := ""
		if p.Active {
			marker = "*"
		}
		_, _ = fmt.Fprintf(w, "| %s | `%s` | `%s` | `%s` | `%s` | `%s` | `%s` |\n",
			marker,
			escapeCLITableCell(p.Name),
			escapeCLITableCell(firstNonEmptyCLI(p.Kind, "local")),
			escapeCLITableCell(configProfileTarget(p)),
			escapeCLITableCell(shortConfigInstanceID(p.InstanceID)),
			escapeCLITableCell(configProfileAuthDisplay(p, "-")),
			escapeCLITableCell(firstNonEmptyCLI(p.Workspace, "-")),
		)
	}
	return nil
}

func renderHumanDockerImageList(w io.Writer, v DockerImageListView) error {
	if v.Status == "unpublished" {
		_, err := fmt.Fprintf(w, "GHCR image %s has no published tags yet.\n%s\n", v.Image, v.Message)
		return err
	}
	if len(v.Items) == 0 {
		_, err := fmt.Fprintf(w, "No public tags found for %s.\n", v.Image)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "IMAGE\tTAG\tSEMVER\tPRERELEASE\tUSED BY")
	for _, it := range v.Items {
		used := "-"
		if len(it.UsedBy) > 0 {
			used = strings.Join(it.UsedBy, ", ")
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%t\t%t\t%s\n",
			it.Image, it.Tag, it.IsSemver, it.IsPrerelease, used)
	}
	return tw.Flush()
}

func renderHumanDockerInstall(w io.Writer, v DockerInstallView) error {
	modeLabel := "Installed"
	if v.DryRun {
		modeLabel = "Dry-Run"
	}
	authDisplay := "(none)"
	if v.HasAuth {
		authDisplay = firstNonEmptyCLI(v.AuthToken, "REDACTED")
	}
	_, _ = fmt.Fprintf(
		w,
		"Docker Stack (%s): %s\nImage:         %s:%s\nContainer:     %s\nStack Prefix:  %s\nCompose Dir:   %s\nServer URL:    %s\nDB Driver:     %s\nWeb UI:        %t\nAuth Token:    %s\nInstance ID:   %s\nActive:        %t\n",
		modeLabel,
		v.Profile,
		v.Image,
		v.Tag,
		v.ContainerName,
		v.StackPrefix,
		v.ComposeDir,
		v.ServerURL,
		v.DBDriver,
		v.UIEnabled,
		authDisplay,
		firstNonEmptyCLI(v.InstanceID, "-"),
		v.Active,
	)
	if v.ConfigFile != "" {
		_, _ = fmt.Fprintf(w, "Config File:   %s\n", v.ConfigFile)
	}
	if !v.Active && v.SwitchCommand != "" {
		_, _ = fmt.Fprintf(w, "\nSwitch active profile: %s\n", v.SwitchCommand)
	}
	return nil
}

func renderHumanDockerStatusList(w io.Writer, v DockerStatusListView) error {
	if len(v.Items) == 0 {
		_, err := fmt.Fprintf(w, "No Docker profiles registered in %s (run 'flowsk docker install' to deploy one).\n",
			firstNonEmptyCLI(v.ConfigFile, "~/.flowsk/config.yaml"))
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ACTIVE\tPROFILE\tSTATE\tHEALTH\tHEALTHZ\tIMAGE\tDB\tENDPOINT\tINSTANCE ID")
	for _, it := range v.Items {
		marker := ""
		if it.Active {
			marker = "*"
		}
		imgRef := "-"
		if it.Image != "" {
			imgRef = it.Image
			if it.Tag != "" {
				imgRef += ":" + it.Tag
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\t%s\n",
			marker,
			it.Profile,
			firstNonEmptyCLI(it.State, "unknown"),
			firstNonEmptyCLI(it.Health, "-"),
			it.HealthzOK,
			imgRef,
			firstNonEmptyCLI(it.DBDriver, "-"),
			firstNonEmptyCLI(it.ServerURL, "-"),
			shortConfigInstanceID(it.InstanceID),
		)
	}
	return tw.Flush()
}

func renderHumanDockerAction(w io.Writer, v DockerActionView) error {
	containerInfo := ""
	if v.ContainerName != "" {
		containerInfo = fmt.Sprintf(" (%s)", v.ContainerName)
	}
	extra := ""
	if v.Action == "removed" && v.PurgedVolumes {
		extra = " (volumes purged)"
	}
	_, err := fmt.Fprintf(w, "Docker stack %q%s %s%s.\n", v.Profile, containerInfo, v.Action, extra)
	return err
}

func renderMarkdownDockerImageList(w io.Writer, v DockerImageListView) error {
	if v.Status == "unpublished" {
		_, err := fmt.Fprintf(w, "_GHCR image `%s` has no published tags yet: %s_\n", escapeCLITableCell(v.Image), escapeCLITableCell(v.Message))
		return err
	}
	if len(v.Items) == 0 {
		_, err := fmt.Fprintf(w, "_No public tags found for `%s`._\n", escapeCLITableCell(v.Image))
		return err
	}
	_, _ = fmt.Fprintf(w, "## Docker Images: `%s`\n\n| Tag | Semver | Prerelease | Used By |\n", escapeCLITableCell(v.Image))
	_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- | :--- |")
	for _, it := range v.Items {
		used := "-"
		if len(it.UsedBy) > 0 {
			used = strings.Join(it.UsedBy, ", ")
		}
		_, _ = fmt.Fprintf(w, "| `%s` | `%t` | `%t` | %s |\n",
			escapeCLITableCell(it.Tag), it.IsSemver, it.IsPrerelease, escapeCLITableCell(used))
	}
	return nil
}

func renderMarkdownDockerInstall(w io.Writer, v DockerInstallView) error {
	_, _ = fmt.Fprintf(w, "## Docker Profile: `%s`\n\n", escapeCLITableCell(v.Profile))
	_, _ = fmt.Fprintf(w, "- **Image**: `%s:%s`\n", escapeCLITableCell(v.Image), escapeCLITableCell(v.Tag))
	_, _ = fmt.Fprintf(w, "- **Server URL**: `%s` | **DB**: `%s` | **UI**: `%t`\n", escapeCLITableCell(v.ServerURL), escapeCLITableCell(v.DBDriver), v.UIEnabled)
	_, _ = fmt.Fprintf(w, "- **Compose Dir**: `%s` | **Instance ID**: `%s`\n", escapeCLITableCell(v.ComposeDir), escapeCLITableCell(firstNonEmptyCLI(v.InstanceID, "-")))
	_, _ = fmt.Fprintf(w, "- **Active**: `%t` | **Dry Run**: `%t`\n", v.Active, v.DryRun)
	if !v.Active && v.SwitchCommand != "" {
		_, _ = fmt.Fprintf(w, "\nRun `%s` to activate this profile.\n", escapeCLITableCell(v.SwitchCommand))
	}
	return nil
}

func renderMarkdownDockerStatusList(w io.Writer, v DockerStatusListView) error {
	if len(v.Items) == 0 {
		_, err := fmt.Fprintln(w, "_No Docker profiles registered._")
		return err
	}
	_, _ = fmt.Fprintln(w, "## Docker Stacks\n\n| Active | Profile | State | Health | Healthz | Image | Endpoint | Instance ID |")
	_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- | :--- | :--- | :--- | :--- | :--- |")
	for _, it := range v.Items {
		marker := ""
		if it.Active {
			marker = "*"
		}
		imgRef := "-"
		if it.Image != "" {
			imgRef = it.Image
			if it.Tag != "" {
				imgRef += ":" + it.Tag
			}
		}
		_, _ = fmt.Fprintf(w, "| %s | `%s` | `%s` | `%s` | `%t` | `%s` | `%s` | `%s` |\n",
			marker,
			escapeCLITableCell(it.Profile),
			escapeCLITableCell(firstNonEmptyCLI(it.State, "unknown")),
			escapeCLITableCell(firstNonEmptyCLI(it.Health, "-")),
			it.HealthzOK,
			escapeCLITableCell(imgRef),
			escapeCLITableCell(firstNonEmptyCLI(it.ServerURL, "-")),
			escapeCLITableCell(shortConfigInstanceID(it.InstanceID)),
		)
	}
	return nil
}

func renderMarkdownDockerAction(w io.Writer, v DockerActionView) error {
	_, err := fmt.Fprintf(w, "Docker profile `%s` **%s** (`purged_volumes=%t`).\n",
		escapeCLITableCell(v.Profile), escapeCLITableCell(v.Action), v.PurgedVolumes)
	return err
}

type syncCountRow struct {
	name string
	src  int64
	dst  int64
}

func syncCountRows(src, dst SyncEntityCountsView) []syncCountRow {
	return []syncCountRow{
		{name: "workspaces", src: src.Workspaces, dst: dst.Workspaces},
		{name: "actors", src: src.Actors, dst: dst.Actors},
		{name: "projects", src: src.Projects, dst: dst.Projects},
		{name: "project_bindings", src: src.ProjectBindings, dst: dst.ProjectBindings},
		{name: "workflow_states", src: src.WorkflowStates, dst: dst.WorkflowStates},
		{name: "labels", src: src.Labels, dst: dst.Labels},
		{name: "objectives", src: src.Objectives, dst: dst.Objectives},
		{name: "tasks", src: src.Tasks, dst: dst.Tasks},
		{name: "task_labels", src: src.TaskLabels, dst: dst.TaskLabels},
		{name: "task_relations", src: src.TaskRelations, dst: dst.TaskRelations},
		{name: "task_comments", src: src.TaskComments, dst: dst.TaskComments},
		{name: "questions", src: src.Questions, dst: dst.Questions},
		{name: "question_tasks", src: src.QuestionTasks, dst: dst.QuestionTasks},
		{name: "project_docs", src: src.ProjectDocs, dst: dst.ProjectDocs},
		{name: "task_docs", src: src.TaskDocs, dst: dst.TaskDocs},
	}
}

type syncDiffRow struct {
	name   string
	counts SyncEntityDiffCountsView
}

func syncDiffRows(d SyncDiffSummaryView) []syncDiffRow {
	all := []syncDiffRow{
		{name: "workspaces", counts: d.Workspaces},
		{name: "actors", counts: d.Actors},
		{name: "projects", counts: d.Projects},
		{name: "project_bindings", counts: d.ProjectBindings},
		{name: "workflow_states", counts: d.WorkflowStates},
		{name: "labels", counts: d.Labels},
		{name: "objectives", counts: d.Objectives},
		{name: "tasks", counts: d.Tasks},
		{name: "task_labels", counts: d.TaskLabels},
		{name: "task_relations", counts: d.TaskRelations},
		{name: "task_comments", counts: d.TaskComments},
		{name: "questions", counts: d.Questions},
		{name: "question_tasks", counts: d.QuestionTasks},
		{name: "project_docs", counts: d.ProjectDocs},
		{name: "task_docs", counts: d.TaskDocs},
	}
	var changed []syncDiffRow
	for _, r := range all {
		if r.counts.Created > 0 || r.counts.Updated > 0 || r.counts.Deleted > 0 {
			changed = append(changed, r)
		}
	}
	return changed
}

func shortSyncDigest(hexDigest string) string {
	trimmed := strings.TrimSpace(hexDigest)
	if trimmed == "" {
		return "-"
	}
	return trimmed[:min(len(trimmed), 12)]
}

func renderCompactSyncStatus(w io.Writer, v SyncStatusView) error {
	_, err := fmt.Fprintf(w, "sync_status status=%s identical=%t self_sync=%t ws=%s src=%q src_id=%s src_fp=%s src_total=%d dst=%q dst_id=%s dst_fp=%s dst_total=%d\n",
		v.Status,
		v.Identical,
		v.SelfSync,
		firstNonEmptyCLI(v.WorkspaceSlug, "-"),
		v.SourceEndpoint,
		v.SourceInstanceID,
		shortSyncDigest(v.SourceFingerprintSHA256),
		v.SourceCounts.Total(),
		v.TargetEndpoint,
		v.TargetInstanceID,
		shortSyncDigest(v.TargetFingerprintSHA256),
		v.TargetCounts.Total(),
	)
	return err
}

func renderCompactSyncDiff(w io.Writer, v SyncDiffView) error {
	_, _ = fmt.Fprintf(w, "sync_diff identical=%t created=%d updated=%d deleted=%d ws=%s src_id=%s dst_id=%s tasks=+%d/~%d/-%d docs=+%d/~%d/-%d\n",
		v.Identical,
		v.Diff.Created,
		v.Diff.Updated,
		v.Diff.Deleted,
		firstNonEmptyCLI(v.WorkspaceSlug, "-"),
		v.SourceInstanceID,
		v.TargetInstanceID,
		v.Diff.Tasks.Created, v.Diff.Tasks.Updated, v.Diff.Tasks.Deleted,
		v.Diff.ProjectDocs.Created+v.Diff.TaskDocs.Created,
		v.Diff.ProjectDocs.Updated+v.Diff.TaskDocs.Updated,
		v.Diff.ProjectDocs.Deleted+v.Diff.TaskDocs.Deleted,
	)
	for _, key := range v.Diff.SampleKeys {
		_, _ = fmt.Fprintf(w, "  %s\n", key)
	}
	return nil
}

func renderCompactSyncImport(w io.Writer, v SyncImportView) error {
	_, _ = fmt.Fprintf(w, "sync_import applied=%t dry_run=%t created=%d updated=%d deleted=%d pre_sync_snapshot=%s ws=%s src_id=%s dst_id=%s target_after_fp=%s\n",
		v.Applied,
		v.DryRun,
		v.Diff.Created,
		v.Diff.Updated,
		v.Diff.Deleted,
		firstNonEmptyCLI(v.PreSyncSnapshotID, "-"),
		firstNonEmptyCLI(v.WorkspaceSlug, "-"),
		v.SourceInstanceID,
		v.TargetInstanceID,
		shortSyncDigest(v.TargetFingerprintAfterSHA256),
	)
	return nil
}

func renderHumanSyncStatus(w io.Writer, v SyncStatusView) error {
	badge := "OUT OF SYNC (DRIFTED)"
	if v.Identical {
		badge = "IN SYNC (IDENTICAL)"
	}
	_, _ = fmt.Fprintf(w, "Sync Status: %s\n", badge)
	_, _ = fmt.Fprintf(w, "Workspace:   %s\n", firstNonEmptyCLI(v.WorkspaceSlug, "(all workspaces)"))
	_, _ = fmt.Fprintf(w, "Source:      %s (%s)\n  Instance:  %s\n  SHA-256:   %s\n",
		v.SourceEndpoint, firstNonEmptyCLI(v.SourceKind, "local"), v.SourceInstanceID, v.SourceFingerprintSHA256)
	_, _ = fmt.Fprintf(w, "Target:      %s (%s)\n  Instance:  %s\n  SHA-256:   %s\n",
		v.TargetEndpoint, firstNonEmptyCLI(v.TargetKind, "local"), v.TargetInstanceID, v.TargetFingerprintSHA256)
	if v.SelfSync {
		_, _ = fmt.Fprintln(w, "Warning:     Source and target share the same instance_id (self-sync is rejected).")
	}
	_, _ = fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "COLLECTION\tSOURCE\tTARGET")
	for _, row := range syncCountRows(v.SourceCounts, v.TargetCounts) {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\n", row.name, row.src, row.dst)
	}
	_, _ = fmt.Fprintf(tw, "TOTAL\t%d\t%d\n", v.SourceCounts.Total(), v.TargetCounts.Total())
	return tw.Flush()
}

func renderHumanSyncDiff(w io.Writer, v SyncDiffView) error {
	_, _ = fmt.Fprintf(w, "Sync Diff Preview: +%d created / ~%d updated / -%d deleted\n",
		v.Diff.Created, v.Diff.Updated, v.Diff.Deleted)
	_, _ = fmt.Fprintf(w, "Workspace:         %s\n", firstNonEmptyCLI(v.WorkspaceSlug, "(all workspaces)"))
	_, _ = fmt.Fprintf(w, "Source:            %s (%s) [instance %s]\n",
		v.SourceEndpoint, firstNonEmptyCLI(v.SourceKind, "local"), v.SourceInstanceID)
	_, _ = fmt.Fprintf(w, "Target:            %s (%s) [instance %s]\n",
		v.TargetEndpoint, firstNonEmptyCLI(v.TargetKind, "local"), v.TargetInstanceID)
	_, _ = fmt.Fprintf(w, "Source SHA-256:    %s\nTarget Before:     %s\nTarget Projected:  %s\n",
		v.SourceFingerprintSHA256, v.TargetFingerprintBeforeSHA256, v.TargetFingerprintAfterSHA256)
	return renderHumanSyncDiffBody(w, v.Diff)
}

func renderHumanSyncImport(w io.Writer, v SyncImportView) error {
	mode := "COMMITTED"
	if v.DryRun || !v.Applied {
		mode = "DRY-RUN (rolled back)"
	}
	_, _ = fmt.Fprintf(w, "Sync Import [%s]: +%d created / ~%d updated / -%d deleted\n",
		mode, v.Diff.Created, v.Diff.Updated, v.Diff.Deleted)
	_, _ = fmt.Fprintf(w, "Workspace:         %s\n", firstNonEmptyCLI(v.WorkspaceSlug, "(all workspaces)"))
	_, _ = fmt.Fprintf(w, "Source:            %s (%s) [instance %s]\n",
		v.SourceEndpoint, firstNonEmptyCLI(v.SourceKind, "local"), v.SourceInstanceID)
	_, _ = fmt.Fprintf(w, "Target:            %s (%s) [instance %s]\n",
		v.TargetEndpoint, firstNonEmptyCLI(v.TargetKind, "local"), v.TargetInstanceID)
	if strings.TrimSpace(v.PreSyncSnapshotID) != "" {
		_, _ = fmt.Fprintf(w, "Pre-Sync Snapshot: %s (rollback: flowsk db snapshot restore %s)\n",
			v.PreSyncSnapshotID, v.PreSyncSnapshotID)
	}
	_, _ = fmt.Fprintf(w, "Target Digest:     %s -> %s\n",
		v.TargetFingerprintBeforeSHA256, v.TargetFingerprintAfterSHA256)
	return renderHumanSyncDiffBody(w, v.Diff)
}

func renderHumanSyncDiffBody(w io.Writer, d SyncDiffSummaryView) error {
	if !d.HasChanges() {
		_, err := fmt.Fprintln(w, "\nNo differences — source and target match.")
		return err
	}
	_, _ = fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "COLLECTION\t+CREATED\t~UPDATED\t-DELETED")
	for _, r := range syncDiffRows(d) {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\n", r.name, r.counts.Created, r.counts.Updated, r.counts.Deleted)
	}
	_, _ = fmt.Fprintf(tw, "TOTAL\t%d\t%d\t%d\n", d.Created, d.Updated, d.Deleted)
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(d.SampleKeys) > 0 {
		_, _ = fmt.Fprintln(w, "\nAffected Sample Keys:")
		for _, k := range d.SampleKeys {
			_, _ = fmt.Fprintf(w, "  %s\n", k)
		}
	}
	return nil
}

func renderMarkdownConfigShow(w io.Writer, v ConfigShowView) error {
	_, _ = fmt.Fprintln(w, "## Flowsk Effective Configuration")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "- **Mode**: `%s` | **Profile**: `%s` | **Instance ID**: `%s`\n",
		escapeCLITableCell(v.Mode),
		escapeCLITableCell(firstNonEmptyCLI(v.Profile, "(default)")),
		escapeCLITableCell(firstNonEmptyCLI(v.InstanceID, "-")),
	)
	_, _ = fmt.Fprintf(w, "- **Workspace**: `%s` | **Project**: `%s` | **Actor**: `%s`\n",
		escapeCLITableCell(v.Workspace),
		escapeCLITableCell(firstNonEmptyCLI(v.Project, "-")),
		escapeCLITableCell(firstNonEmptyCLI(v.Actor, "-")),
	)
	_, _ = fmt.Fprintf(w, "- **Config File**: `%s`\n", escapeCLITableCell(v.ConfigFile))
	if v.DBPath != "" {
		_, _ = fmt.Fprintf(w, "- **Local SQLite DB**: `%s`\n", escapeCLITableCell(v.DBPath))
	}
	if v.ServerURL != "" {
		_, _ = fmt.Fprintf(w, "- **Server URL**: `%s`\n", escapeCLITableCell(v.ServerURL))
	}
	return nil
}

func renderMarkdownDoctorReport(w io.Writer, v DoctorReportView) error {
	_, _ = fmt.Fprintf(w, "## Flowsk Doctor (`%s`)\n\n", escapeCLITableCell(v.Version))
	_, _ = fmt.Fprintf(w, "- **Mode**: `%s` | **Instance ID**: `%s` | **Summary**: `%d ok`, `%d warn`, `%d fail`\n\n",
		escapeCLITableCell(v.Mode),
		escapeCLITableCell(firstNonEmptyCLI(v.InstanceID, "-")),
		v.OKCount, v.WarnCount, v.FailCount,
	)
	_, _ = fmt.Fprintln(w, "| Status | Check | Summary |")
	_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- |")
	for _, c := range v.Checks {
		_, _ = fmt.Fprintf(w, "| `%s` | `%s` | %s |\n",
			escapeCLITableCell(c.Status), escapeCLITableCell(c.Name), escapeCLITableCell(c.Summary))
	}
	return nil
}

func renderMarkdownSyncStatus(w io.Writer, v SyncStatusView) error {
	_, _ = fmt.Fprintf(w, "## Sync Status: `%s`\n\n", escapeCLITableCell(v.Status))
	_, _ = fmt.Fprintf(w, "- **Workspace**: `%s`\n", escapeCLITableCell(firstNonEmptyCLI(v.WorkspaceSlug, "(all)")))
	_, _ = fmt.Fprintf(w, "- **Source**: `%s` (`%s`) — instance `%s`, sha256 `%s`\n",
		escapeCLITableCell(v.SourceEndpoint), escapeCLITableCell(firstNonEmptyCLI(v.SourceKind, "local")),
		escapeCLITableCell(v.SourceInstanceID), escapeCLITableCell(v.SourceFingerprintSHA256))
	_, _ = fmt.Fprintf(w, "- **Target**: `%s` (`%s`) — instance `%s`, sha256 `%s`\n\n",
		escapeCLITableCell(v.TargetEndpoint), escapeCLITableCell(firstNonEmptyCLI(v.TargetKind, "local")),
		escapeCLITableCell(v.TargetInstanceID), escapeCLITableCell(v.TargetFingerprintSHA256))
	_, _ = fmt.Fprintln(w, "| Collection | Source | Target |")
	_, _ = fmt.Fprintln(w, "| :--- | ---: | ---: |")
	for _, row := range syncCountRows(v.SourceCounts, v.TargetCounts) {
		_, _ = fmt.Fprintf(w, "| `%s` | %d | %d |\n", row.name, row.src, row.dst)
	}
	_, _ = fmt.Fprintf(w, "| **total** | **%d** | **%d** |\n", v.SourceCounts.Total(), v.TargetCounts.Total())
	return nil
}

func renderMarkdownSyncDiff(w io.Writer, v SyncDiffView) error {
	_, _ = fmt.Fprintf(w, "## Sync Diff Preview (`+%d / ~%d / -%d`)\n\n", v.Diff.Created, v.Diff.Updated, v.Diff.Deleted)
	_, _ = fmt.Fprintf(w, "- **Workspace**: `%s` | **Identical**: `%t`\n", escapeCLITableCell(firstNonEmptyCLI(v.WorkspaceSlug, "(all)")), v.Identical)
	_, _ = fmt.Fprintf(w, "- **Source**: `%s` (instance `%s`, sha256 `%s`)\n",
		escapeCLITableCell(v.SourceEndpoint), escapeCLITableCell(v.SourceInstanceID), escapeCLITableCell(v.SourceFingerprintSHA256))
	_, _ = fmt.Fprintf(w, "- **Target**: `%s` (instance `%s`, before `%s`, projected `%s`)\n\n",
		escapeCLITableCell(v.TargetEndpoint), escapeCLITableCell(v.TargetInstanceID),
		escapeCLITableCell(v.TargetFingerprintBeforeSHA256), escapeCLITableCell(v.TargetFingerprintAfterSHA256))
	return renderMarkdownSyncDiffTable(w, v.Diff)
}

func renderMarkdownSyncImport(w io.Writer, v SyncImportView) error {
	mode := "COMMITTED"
	if v.DryRun || !v.Applied {
		mode = "DRY-RUN"
	}
	_, _ = fmt.Fprintf(w, "## Sync Import (`%s` · `+%d / ~%d / -%d`)\n\n", mode, v.Diff.Created, v.Diff.Updated, v.Diff.Deleted)
	_, _ = fmt.Fprintf(w, "- **Workspace**: `%s` | **Applied**: `%t` | **Dry Run**: `%t`\n",
		escapeCLITableCell(firstNonEmptyCLI(v.WorkspaceSlug, "(all)")), v.Applied, v.DryRun)
	_, _ = fmt.Fprintf(w, "- **Source**: `%s` (instance `%s`)\n", escapeCLITableCell(v.SourceEndpoint), escapeCLITableCell(v.SourceInstanceID))
	_, _ = fmt.Fprintf(w, "- **Target**: `%s` (instance `%s`)\n", escapeCLITableCell(v.TargetEndpoint), escapeCLITableCell(v.TargetInstanceID))
	if strings.TrimSpace(v.PreSyncSnapshotID) != "" {
		_, _ = fmt.Fprintf(w, "- **Pre-Sync Snapshot**: `%s`\n", escapeCLITableCell(v.PreSyncSnapshotID))
	}
	_, _ = fmt.Fprintf(w, "- **Target Digest**: `%s` -> `%s`\n\n",
		escapeCLITableCell(v.TargetFingerprintBeforeSHA256), escapeCLITableCell(v.TargetFingerprintAfterSHA256))
	return renderMarkdownSyncDiffTable(w, v.Diff)
}

func renderMarkdownSyncDiffTable(w io.Writer, d SyncDiffSummaryView) error {
	if !d.HasChanges() {
		_, err := fmt.Fprintln(w, "_No differences detected._")
		return err
	}
	_, _ = fmt.Fprintln(w, "| Collection | +Created | ~Updated | -Deleted |")
	_, _ = fmt.Fprintln(w, "| :--- | ---: | ---: | ---: |")
	for _, r := range syncDiffRows(d) {
		_, _ = fmt.Fprintf(w, "| `%s` | %d | %d | %d |\n", r.name, r.counts.Created, r.counts.Updated, r.counts.Deleted)
	}
	_, _ = fmt.Fprintf(w, "| **total** | **%d** | **%d** | **%d** |\n", d.Created, d.Updated, d.Deleted)
	if len(d.SampleKeys) > 0 {
		_, _ = fmt.Fprintln(w, "\n### Sample Keys")
		for _, k := range d.SampleKeys {
			_, _ = fmt.Fprintf(w, "- `%s`\n", escapeCLITableCell(k))
		}
	}
	return nil
}

func renderCompactIntegrationConnection(w io.Writer, v IntegrationConnectionView) error {
	_, err := fmt.Fprintf(w, "integration_connection id=%s name=%q provider=%s enabled=%t has_token=%t hint=%s poll_s=%d team=%s base_url=%s\n",
		firstNonEmptyCLI(v.ID, "-"),
		firstNonEmptyCLI(v.DisplayName, "ClickUp"),
		firstNonEmptyCLI(v.Provider, clickupProviderSlug),
		v.Enabled,
		v.HasAPIToken,
		firstNonEmptyCLI(v.APITokenHint, "-"),
		v.PollIntervalSeconds,
		firstNonEmptyCLI(v.DefaultTeamName, v.DefaultTeamID, "-"),
		firstNonEmptyCLI(v.APIBaseURL, "default"),
	)
	return err
}

func renderCompactIntegrationConnectionsList(w io.Writer, v IntegrationConnectionsListView) error {
	_, _ = fmt.Fprintf(w, "integration_connections provider=%s count=%d\n",
		firstNonEmptyCLI(v.Provider, clickupProviderSlug), len(v.Connections))
	for _, c := range v.Connections {
		if err := renderCompactIntegrationConnection(w, c); err != nil {
			return err
		}
	}
	return nil
}

func renderCompactIntegrationTest(w io.Writer, v IntegrationTestView) error {
	_, err := fmt.Fprintf(w, "integration_test provider=%s ok=%t user=%s user_id=%s teams=%d\n",
		firstNonEmptyCLI(v.Provider, clickupProviderSlug),
		v.OK,
		firstNonEmptyCLI(v.User.Username, "-"),
		firstNonEmptyCLI(v.User.ID, "-"),
		len(v.Teams),
	)
	return err
}

func renderCompactIntegrationHierarchy(w io.Writer, v IntegrationHierarchyView) error {
	_, _ = fmt.Fprintf(w, "integration_hierarchy provider=%s user=%s teams=%d\n",
		firstNonEmptyCLI(v.Provider, clickupProviderSlug),
		firstNonEmptyCLI(v.User.Username, "-"),
		len(v.Teams),
	)
	for _, tm := range v.Teams {
		for _, sp := range tm.Spaces {
			for _, fl := range sp.Folders {
				for _, l := range fl.Lists {
					_, _ = fmt.Fprintf(w, "list team=%s space=%s folder=%s id=%s name=%q statuses=%d\n",
						tm.ID, sp.ID, fl.ID, l.ID, l.Name, len(l.Statuses))
				}
			}
			for _, l := range sp.FolderlessLists {
				_, _ = fmt.Fprintf(w, "list team=%s space=%s folder=- id=%s name=%q statuses=%d\n",
					tm.ID, sp.ID, l.ID, l.Name, len(l.Statuses))
			}
		}
	}
	return nil
}

func renderCompactIntegrationBinding(w io.Writer, v IntegrationBindingView) error {
	scope := firstNonEmptyCLI(v.ScopeKind, "list")
	targetID := v.ExternalListID
	targetName := firstNonEmptyCLI(v.ExternalListName, v.ExternalListID)
	if scope == "folder" {
		targetID = v.ExternalFolderID
		targetName = firstNonEmptyCLI(v.ExternalFolderName, v.ExternalFolderID)
	}
	_, err := fmt.Fprintf(w, "integration_binding id=%s project=%s provider=%s scope=%s target=%s name=%q auto_archive=%t dir=%s enabled=%t status=%s cursor=%d\n",
		v.ID,
		v.ProjectID,
		firstNonEmptyCLI(v.Provider, clickupProviderSlug),
		scope,
		targetID,
		targetName,
		v.AutoArchiveUpstream,
		firstNonEmptyCLI(v.SyncDirection, "pull_only"),
		v.Enabled,
		firstNonEmptyCLI(v.LastSyncStatus, "idle"),
		v.LastCursorMS,
	)
	return err
}

func renderCompactIntegrationStatus(w io.Writer, v IntegrationStatusView) error {
	if v.Connection == nil {
		_, _ = fmt.Fprintf(w, "integration_status provider=%s configured=false bindings=%d\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug), len(v.Bindings))
	} else {
		_, _ = fmt.Fprintf(w, "integration_status provider=%s configured=true enabled=%t has_token=%t hint=%s poll_s=%d bindings=%d\n",
			firstNonEmptyCLI(v.Provider, clickupProviderSlug),
			v.Connection.Enabled,
			v.Connection.HasAPIToken,
			firstNonEmptyCLI(v.Connection.APITokenHint, "-"),
			v.Connection.PollIntervalSeconds,
			len(v.Bindings),
		)
	}
	for _, b := range v.Bindings {
		if err := renderCompactIntegrationBinding(w, b); err != nil {
			return err
		}
	}
	return nil
}

func renderCompactIntegrationTriggerSync(w io.Writer, v IntegrationTriggerSyncView) error {
	s := v.Summary
	_, _ = fmt.Fprintf(w, "integration_sync provider=%s dry_run=%t fetched=%d created=%d updated=%d pushed=%d drifted=%d archived=%d skipped=%d errors=%d replies=%d bindings=%d\n",
		firstNonEmptyCLI(v.Provider, s.Provider, clickupProviderSlug),
		s.DryRun, s.Fetched, s.Created, s.Updated, s.Pushed, s.Drifted, s.Archived, s.Skipped, s.Errors, s.QuestionRepliesSynced, len(v.Bindings),
	)
	for _, it := range s.Items {
		_, _ = fmt.Fprintf(w, "sync_item action=%s key=%s ext=%s url=%s reason=%q\n",
			it.Action, firstNonEmptyCLI(it.TaskKey, "-"), firstNonEmptyCLI(it.ExternalID, "-"),
			firstNonEmptyCLI(it.ExternalURL, "-"), singleLine(it.Reason))
	}
	return nil
}

func renderHumanIntegrationConnection(w io.Writer, v IntegrationConnectionView) error {
	_, _ = fmt.Fprintf(w, "Integration Connection: %s [%s] (%s)\n", firstNonEmptyCLI(v.DisplayName, "ClickUp"), firstNonEmptyCLI(v.Provider, clickupProviderSlug), v.ID)
	_, _ = fmt.Fprintf(w, "  Enabled:      %t\n", v.Enabled)
	_, _ = fmt.Fprintf(w, "  API Token:    configured=%t (%s)\n", v.HasAPIToken, firstNonEmptyCLI(v.APITokenHint, "not set"))
	_, _ = fmt.Fprintf(w, "  Poll Every:   %ds\n", v.PollIntervalSeconds)
	if strings.TrimSpace(v.APIBaseURL) != "" {
		_, _ = fmt.Fprintf(w, "  API Base URL: %s\n", v.APIBaseURL)
	}
	if strings.TrimSpace(v.DefaultTeamID) != "" || strings.TrimSpace(v.DefaultTeamName) != "" {
		_, _ = fmt.Fprintf(w, "  Default Team: %s (%s)\n", firstNonEmptyCLI(v.DefaultTeamName, "-"), firstNonEmptyCLI(v.DefaultTeamID, "-"))
	}
	if v.LastTestedAt != nil {
		_, _ = fmt.Fprintf(w, "  Last Tested:  %s\n", v.LastTestedAt.UTC().Format(time.RFC3339))
	}
	if strings.TrimSpace(v.LastError) != "" {
		_, _ = fmt.Fprintf(w, "  Last Error:   %s\n", singleLine(v.LastError))
	}
	return nil
}

func renderHumanIntegrationConnectionsList(w io.Writer, v IntegrationConnectionsListView) error {
	if len(v.Connections) == 0 {
		_, err := fmt.Fprintf(w, "No %s connections configured.\n", firstNonEmptyCLI(v.Provider, clickupProviderSlug))
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tPROVIDER\tENABLED\tTOKEN\tPOLL")
	for _, c := range v.Connections {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%ds\n",
			c.ID, firstNonEmptyCLI(c.DisplayName, "ClickUp"), firstNonEmptyCLI(c.Provider, clickupProviderSlug),
			c.Enabled, firstNonEmptyCLI(c.APITokenHint, "not set"), c.PollIntervalSeconds)
	}
	return tw.Flush()
}

func renderHumanIntegrationTest(w io.Writer, v IntegrationTestView) error {
	_, _ = fmt.Fprintf(w, "Integration Test (%s): ok=%t\n", firstNonEmptyCLI(v.Provider, clickupProviderSlug), v.OK)
	_, _ = fmt.Fprintf(w, "  User:  %s (id=%s)\n", firstNonEmptyCLI(v.User.Username, "-"), firstNonEmptyCLI(v.User.ID, "-"))
	for _, tm := range v.Teams {
		_, _ = fmt.Fprintf(w, "  Team:  %s (id=%s)\n", tm.Name, tm.ID)
	}
	if v.Connection != nil {
		_, _ = fmt.Fprintf(w, "  Token: configured=%t (%s)\n", v.Connection.HasAPIToken, firstNonEmptyCLI(v.Connection.APITokenHint, "not set"))
	}
	return nil
}

func renderHumanIntegrationHierarchy(w io.Writer, v IntegrationHierarchyView) error {
	_, _ = fmt.Fprintf(w, "ClickUp Hierarchy (user: %s <%s>)\n", firstNonEmptyCLI(v.User.Username, "-"), firstNonEmptyCLI(v.User.Email, "-"))
	for _, tm := range v.Teams {
		_, _ = fmt.Fprintf(w, "Team: %s (id=%s)\n", tm.Name, tm.ID)
		for _, sp := range tm.Spaces {
			_, _ = fmt.Fprintf(w, "  Space: %s (id=%s)\n", sp.Name, sp.ID)
			for _, fl := range sp.Folders {
				_, _ = fmt.Fprintf(w, "    Folder: %s (id=%s)\n", fl.Name, fl.ID)
				for _, l := range fl.Lists {
					_, _ = fmt.Fprintf(w, "      List: %s (id=%s statuses=%s)\n", l.Name, l.ID, joinIntegrationStatusNames(l.Statuses))
				}
			}
			for _, l := range sp.FolderlessLists {
				_, _ = fmt.Fprintf(w, "    List (folderless): %s (id=%s statuses=%s)\n", l.Name, l.ID, joinIntegrationStatusNames(l.Statuses))
			}
		}
	}
	return nil
}

func renderHumanIntegrationBinding(w io.Writer, v IntegrationBindingView) error {
	scope := firstNonEmptyCLI(v.ScopeKind, "list")
	_, _ = fmt.Fprintf(w, "Project Binding %s (%s · scope=%s)\n", v.ID, firstNonEmptyCLI(v.Provider, clickupProviderSlug), scope)
	_, _ = fmt.Fprintf(w, "  Project:        %s\n", v.ProjectID)
	if scope == "folder" {
		_, _ = fmt.Fprintf(w, "  External Folder:%s (id=%s · all sprints/lists)\n", " "+firstNonEmptyCLI(v.ExternalFolderName, "-"), v.ExternalFolderID)
	} else {
		_, _ = fmt.Fprintf(w, "  External List:  %s (id=%s)\n", firstNonEmptyCLI(v.ExternalListName, "-"), v.ExternalListID)
	}
	_, _ = fmt.Fprintf(w, "  Sync Direction: %s | Enabled: %t\n", firstNonEmptyCLI(v.SyncDirection, "pull_only"), v.Enabled)
	_, _ = fmt.Fprintf(w, "  Filters:        only_mine=%t include_closed=%t auto_archive=%t\n", v.OnlyAssignedToMe, v.IncludeClosed, v.AutoArchiveUpstream)
	_, _ = fmt.Fprintf(w, "  Sync Health:    status=%s cursor=%d\n", firstNonEmptyCLI(v.LastSyncStatus, "idle"), v.LastCursorMS)
	if strings.TrimSpace(v.LastSyncError) != "" {
		_, _ = fmt.Fprintf(w, "  Last Error:     %s\n", singleLine(v.LastSyncError))
	}
	return nil
}

func renderHumanIntegrationStatus(w io.Writer, v IntegrationStatusView) error {
	if v.Connection == nil {
		_, _ = fmt.Fprintf(w, "Integration Status (%s): not configured\n", firstNonEmptyCLI(v.Provider, clickupProviderSlug))
	} else {
		if err := renderHumanIntegrationConnection(w, *v.Connection); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(w, "\nProject Bindings (%d):\n", len(v.Bindings))
	if len(v.Bindings) == 0 {
		_, _ = fmt.Fprintln(w, "  (none)")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "BINDING\tPROJECT\tLIST\tDIRECTION\tENABLED\tSTATUS\tLAST SYNC")
	for _, b := range v.Bindings {
		lastSync := "-"
		if b.LastSyncedAt != nil && !b.LastSyncedAt.IsZero() {
			lastSync = b.LastSyncedAt.UTC().Format(time.RFC3339)
		}
		targetLabel := fmt.Sprintf("%s (%s)", firstNonEmptyCLI(b.ExternalListName, "-"), b.ExternalListID)
		if firstNonEmptyCLI(b.ScopeKind, "list") == "folder" {
			targetLabel = fmt.Sprintf("folder:%s (%s)", firstNonEmptyCLI(b.ExternalFolderName, "-"), b.ExternalFolderID)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\t%s\n",
			b.ID, b.ProjectID, targetLabel,
			firstNonEmptyCLI(b.SyncDirection, "pull_only"), b.Enabled, firstNonEmptyCLI(b.LastSyncStatus, "idle"), lastSync)
	}
	return tw.Flush()
}

func renderHumanIntegrationTriggerSync(w io.Writer, v IntegrationTriggerSyncView) error {
	s := v.Summary
	mode := "LIVE"
	if s.DryRun {
		mode = "DRY-RUN"
	}
	_, _ = fmt.Fprintf(w, "ClickUp Sync [%s]: fetched=%d created=%d updated=%d pushed=%d drifted=%d archived=%d skipped=%d errors=%d",
		mode, s.Fetched, s.Created, s.Updated, s.Pushed, s.Drifted, s.Archived, s.Skipped, s.Errors)
	if s.QuestionRepliesSynced > 0 {
		_, _ = fmt.Fprintf(w, " replies=%d", s.QuestionRepliesSynced)
	}
	_, _ = fmt.Fprintln(w)
	if len(s.Items) > 0 {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ACTION\tTASK\tEXT ID\tURL\tREASON")
		for _, it := range s.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				it.Action, firstNonEmptyCLI(it.TaskKey, "-"), firstNonEmptyCLI(it.ExternalID, "-"),
				firstNonEmptyCLI(it.ExternalURL, "-"), singleLine(it.Reason))
		}
		return tw.Flush()
	}
	return nil
}

func renderMarkdownIntegrationConnection(w io.Writer, v IntegrationConnectionView) error {
	_, _ = fmt.Fprintf(w, "## Integration Connection: `%s`\n\n", escapeCLITableCell(firstNonEmptyCLI(v.Provider, clickupProviderSlug)))
	_, _ = fmt.Fprintf(w, "- **Enabled**: `%t` | **Token Saved**: `%t` (`%s`) | **Poll Interval**: `%ds`\n",
		v.Enabled, v.HasAPIToken, escapeCLITableCell(firstNonEmptyCLI(v.APITokenHint, "none")), v.PollIntervalSeconds)
	if strings.TrimSpace(v.DefaultTeamID) != "" {
		_, _ = fmt.Fprintf(w, "- **Default Team**: `%s` (`%s`)\n", escapeCLITableCell(firstNonEmptyCLI(v.DefaultTeamName, "-")), escapeCLITableCell(v.DefaultTeamID))
	}
	if strings.TrimSpace(v.APIBaseURL) != "" {
		_, _ = fmt.Fprintf(w, "- **API Base URL**: `%s`\n", escapeCLITableCell(v.APIBaseURL))
	}
	return nil
}

func renderMarkdownIntegrationTest(w io.Writer, v IntegrationTestView) error {
	_, _ = fmt.Fprintf(w, "## Integration Test (`%s`): `ok=%t`\n\n", escapeCLITableCell(firstNonEmptyCLI(v.Provider, clickupProviderSlug)), v.OK)
	_, _ = fmt.Fprintf(w, "- **User**: `%s` (`%s`)\n- **Teams**: %d\n", escapeCLITableCell(v.User.Username), escapeCLITableCell(v.User.ID), len(v.Teams))
	return nil
}

func renderMarkdownIntegrationHierarchy(w io.Writer, v IntegrationHierarchyView) error {
	_, _ = fmt.Fprintf(w, "## ClickUp Hierarchy (`%s`)\n\n", escapeCLITableCell(v.User.Username))
	_, _ = fmt.Fprintln(w, "| Team | Space | Folder | List ID | List Name | Statuses |")
	_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- | :--- | :--- | :--- |")
	for _, tm := range v.Teams {
		for _, sp := range tm.Spaces {
			for _, fl := range sp.Folders {
				for _, l := range fl.Lists {
					_, _ = fmt.Fprintf(w, "| %s | %s | %s | `%s` | %s | %s |\n",
						escapeCLITableCell(tm.Name), escapeCLITableCell(sp.Name), escapeCLITableCell(fl.Name),
						escapeCLITableCell(l.ID), escapeCLITableCell(l.Name), escapeCLITableCell(joinIntegrationStatusNames(l.Statuses)))
				}
			}
			for _, l := range sp.FolderlessLists {
				_, _ = fmt.Fprintf(w, "| %s | %s | _-_ | `%s` | %s | %s |\n",
					escapeCLITableCell(tm.Name), escapeCLITableCell(sp.Name),
					escapeCLITableCell(l.ID), escapeCLITableCell(l.Name), escapeCLITableCell(joinIntegrationStatusNames(l.Statuses)))
			}
		}
	}
	return nil
}

func renderMarkdownIntegrationBinding(w io.Writer, v IntegrationBindingView) error {
	scope := firstNonEmptyCLI(v.ScopeKind, "list")
	if scope == "folder" {
		_, _ = fmt.Fprintf(w, "- **Binding** `%s`: project `%s` <-> folder `%s` (`%s`, `%s`, auto_archive=`%t`, enabled=`%t`, status=`%s`)\n",
			escapeCLITableCell(v.ID), escapeCLITableCell(v.ProjectID), escapeCLITableCell(v.ExternalFolderName),
			escapeCLITableCell(v.ExternalFolderID), escapeCLITableCell(v.SyncDirection), v.AutoArchiveUpstream, v.Enabled, escapeCLITableCell(v.LastSyncStatus))
		return nil
	}
	_, _ = fmt.Fprintf(w, "- **Binding** `%s`: project `%s` <-> list `%s` (`%s`, `%s`, enabled=`%t`, status=`%s`)\n",
		escapeCLITableCell(v.ID), escapeCLITableCell(v.ProjectID), escapeCLITableCell(v.ExternalListName),
		escapeCLITableCell(v.ExternalListID), escapeCLITableCell(v.SyncDirection), v.Enabled, escapeCLITableCell(v.LastSyncStatus))
	return nil
}

func renderMarkdownIntegrationStatus(w io.Writer, v IntegrationStatusView) error {
	if v.Connection == nil {
		_, _ = fmt.Fprintf(w, "## Integration Status (`%s`)\n\n_Not configured._\n\n", escapeCLITableCell(firstNonEmptyCLI(v.Provider, clickupProviderSlug)))
	} else if err := renderMarkdownIntegrationConnection(w, *v.Connection); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "\n### Bindings (%d)\n", len(v.Bindings))
	for _, b := range v.Bindings {
		if err := renderMarkdownIntegrationBinding(w, b); err != nil {
			return err
		}
	}
	return nil
}

func renderMarkdownIntegrationTriggerSync(w io.Writer, v IntegrationTriggerSyncView) error {
	s := v.Summary
	_, _ = fmt.Fprintf(w, "## ClickUp Sync (`dry_run=%t`)\n\n", s.DryRun)
	_, _ = fmt.Fprintf(w, "- **Fetched**: %d | **Created**: %d | **Updated**: %d | **Pushed**: %d | **Drifted**: %d | **Skipped**: %d | **Errors**: %d | **Replies**: %d\n",
		s.Fetched, s.Created, s.Updated, s.Pushed, s.Drifted, s.Skipped, s.Errors, s.QuestionRepliesSynced)
	return nil
}

func joinIntegrationStatusNames(opts []IntegrationStatusOptionView) string {
	if len(opts) == 0 {
		return "-"
	}
	names := make([]string, 0, len(opts))
	for _, o := range opts {
		names = append(names, o.Name)
	}
	return strings.Join(names, ", ")
}

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func ensureTrailingNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
