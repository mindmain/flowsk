// File doctor_install_update_test.go tests the 3-stage Lip Gloss + Bubble Tea
// `flowsk install` and `flowsk uninstall` TUI models and CLI execution,
// `flowsk doctor` diagnostics (skill hash verification, MCP checks, orphan prune
// warnings, DB health), and `flowsk update` (`--check`, `--only-skill`, bare
// self-update + two-phase re-exec, and `--docker` profile upgrades).
package cli_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/skill"
	"github.com/mindmain/flowsk/internal/version"
)

func TestInstallAndUninstallTUIModelsInteractiveFlow(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}

	statuses, err := skill.InspectAll(home)
	if err != nil {
		t.Fatalf("InspectAll: %v", err)
	}

	model := cli.NewInstallTUIModel(statuses, nil)

	// 1. Default Skill selection MUST be ONLY Universal Agents (~/.agents), NOT other detected providers!
	initialSkillTargets := model.SelectedTargets()
	if len(initialSkillTargets) != 1 || initialSkillTargets[0].ID != skill.ProviderAgents {
		t.Fatalf("expected ONLY Universal (%q) Skill pre-selected by default, got %+v", skill.ProviderAgents, initialSkillTargets)
	}

	// 2. Default MCP selection MUST ALSO be ONLY Universal Agents (~/.agents/mcp.json), NOT auto-selecting codex/antigravity!
	initialMCPTargets := model.SelectedMCPTargets()
	if len(initialMCPTargets) != 1 || initialMCPTargets[0].ID != skill.ProviderAgents {
		t.Fatalf("expected ONLY Universal (%q -> ~/.agents/mcp.json) MCP pre-selected by default, got %+v", skill.ProviderAgents, initialMCPTargets)
	}

	stage1View := model.View()
	if !strings.Contains(stage1View, "Step 1/3") || !strings.Contains(stage1View, "Universal Agents (~/.agents)") {
		t.Fatalf("unexpected Stage 1 view:\n%s", stage1View)
	}

	// Advance to Stage 2 (MCP), verify `~/.agents/mcp.json` is listed, toggle Codex ON as well (row 2), then advance to Stage 3.
	_, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	stage2View := model.View()
	if !strings.Contains(stage2View, "Step 2/3") || !strings.Contains(stage2View, ".agents/mcp.json") {
		t.Fatalf("expected Stage 2 MCP selector view with .agents/mcp.json, got:\n%s", stage2View)
	}

	_, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})                        // row 1 = claude
	_, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})                        // row 2 = codex
	_, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}}) // toggle codex ON
	_, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})

	stage3View := model.View()
	if !strings.Contains(stage3View, "Step 3/3") ||
		!strings.Contains(stage3View, "1. Global Skill") ||
		!strings.Contains(stage3View, "2. Flowsk MCP Server") ||
		!strings.Contains(stage3View, "Confirm & Install") {
		t.Fatalf("expected Stage 3 confirmation view showing both Skill and MCP, got:\n%s", stage3View)
	}

	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil || !model.Confirmed() || model.Canceled() {
		t.Fatalf("expected model Confirmed()=true and quit cmd after Enter")
	}
	if len(model.SelectedMCPTargets()) != 2 {
		t.Fatalf("expected 2 selected MCP targets (agents + codex), got %+v", model.SelectedMCPTargets())
	}

	// Install those choices on disk, then test UninstallTUIModel pre-selects ONLY what is actually installed!
	for _, st := range model.SelectedTargets() {
		if _, err := skill.InstallToProvider(st); err != nil {
			t.Fatal(err)
		}
	}
	for _, mt := range model.SelectedMCPTargets() {
		if _, err := skill.InstallMCPToProvider(mt, "flowsk"); err != nil {
			t.Fatal(err)
		}
	}

	postStatuses, err := skill.InspectAll(home)
	if err != nil {
		t.Fatal(err)
	}
	unModel := cli.NewUninstallTUIModel(postStatuses, nil, nil)
	if len(unModel.SelectedTargets()) != 1 || unModel.SelectedTargets()[0].ID != skill.ProviderAgents {
		t.Fatalf("expected UninstallTUIModel to pre-select 1 installed skill (agents), got %+v", unModel.SelectedTargets())
	}
	if len(unModel.SelectedMCPTargets()) != 2 {
		t.Fatalf("expected UninstallTUIModel to pre-select 2 configured MCPs (agents + codex), got %+v", unModel.SelectedMCPTargets())
	}
	_, _ = unModel.Update(tea.KeyMsg{Type: tea.KeyEnter})
	_, _ = unModel.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(unModel.View(), "Confirm & Uninstall") {
		t.Fatalf("expected Confirm & Uninstall view, got:\n%s", unModel.View())
	}
	_, unCmd := unModel.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if unCmd == nil || !unModel.Confirmed() {
		t.Fatal("expected UninstallTUIModel Confirmed()=true")
	}
}

func TestInstallDoctorAndUninstallCommandsEndToEnd(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	userHome := t.TempDir()
	t.Setenv("FLOWSK_HOME", flowskHome)
	t.Setenv("HOME", userHome)

	// Simulate Codex and Antigravity present on this workstation (must NOT be auto-modified by default install!).
	if err := os.MkdirAll(filepath.Join(userHome, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(userHome, ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := newInMemoryEnv()
	env.allMigrationsApplied = true
	env.orphanCnt = 2 // Trigger orphan prune warning in doctor!

	if err := os.MkdirAll(flowskHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flowskHome, "flowsk.db"), []byte("sqlite-placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Before `flowsk install`, `flowsk doctor` warns about missing skills, missing MCP, and orphans.
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"doctor", "--home", userHome, "--format", "json"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("flowsk doctor (pre-install) failed: %v", err)
		}
		var rep cli.DoctorReportView
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal DoctorReportView: %v\nraw=%s", err, out.String())
		}
		if rep.WarnCount < 3 {
			t.Fatalf("expected warnings for missing skills, missing MCP, and orphan resources, got %+v", rep)
		}
	}

	// 2. Run `flowsk install --yes` with ZERO provider flags -> installs ONLY into Universal (~/.agents):
	//    Skills -> ~/.agents/skills/flowsk-{plan,dev,review}/SKILL.md
	//    MCP    -> ~/.agents/mcp.json
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"install", "--home", userHome, "--mcp-command", "flowsk", "--yes", "--format", "json"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("flowsk install --yes failed: %v", err)
		}
		var inst cli.InstallSkillView
		if err := json.Unmarshal(out.Bytes(), &inst); err != nil {
			t.Fatalf("unmarshal InstallSkillView: %v", err)
		}
		if inst.InstalledCount != 1 || len(inst.Items) != 1 || inst.Items[0].ProviderID != skill.ProviderAgents {
			t.Fatalf("expected default Skill install into 'agents' only, got %+v", inst)
		}
		if inst.MCPInstalledCount != 1 || len(inst.MCPItems) != 1 || inst.MCPItems[0].ProviderID != skill.ProviderAgents {
			t.Fatalf("expected default MCP install into 'agents' (~/.agents/mcp.json) only, got %+v", inst)
		}
		if _, err := os.Stat(filepath.Join(userHome, ".codex", "config.toml")); !os.IsNotExist(err) {
			t.Fatal("expected ~/.codex/config.toml NOT to be created when only Universal default was selected")
		}
		for _, skillName := range []string{skill.SkillPlanName, skill.SkillDevName, skill.SkillReviewName} {
			if _, err := os.Stat(filepath.Join(userHome, ".agents", "skills", skillName, "SKILL.md")); err != nil {
				t.Fatalf("expected %s/SKILL.md to be installed under ~/.agents/skills: %v", skillName, err)
			}
		}
	}

	// 3. Clear orphans and verify `flowsk doctor --strict` passes with 0 warnings!
	env.orphanCnt = 0
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"doctor", "--home", userHome, "--strict", "--format", "human"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("flowsk doctor --strict expected 0 warnings after install & prune, got err=%v\nout=%s", err, out.String())
		}
		if !strings.Contains(out.String(), "FLOWSK DOCTOR") || !strings.Contains(out.String(), "[mcp ✓]") {
			t.Fatalf("expected [mcp ✓] badge on Universal Agents in doctor output:\n%s", out.String())
		}
	}

	// 4. Run `flowsk uninstall --yes` -> removes ~/.agents/skills/flowsk-{plan,dev,review}/SKILL.md and ~/.agents/mcp.json!
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"uninstall", "--home", userHome, "--yes", "--format", "json"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("flowsk uninstall --yes failed: %v", err)
		}
		var uninst cli.UninstallSkillView
		if err := json.Unmarshal(out.Bytes(), &uninst); err != nil {
			t.Fatalf("unmarshal UninstallSkillView: %v", err)
		}
		if uninst.RemovedSkillCount != 1 || uninst.RemovedMCPCount != 1 {
			t.Fatalf("expected 1 removed skill and 1 removed MCP, got %+v", uninst)
		}
		for _, skillName := range []string{skill.SkillPlanName, skill.SkillDevName, skill.SkillReviewName} {
			if _, err := os.Stat(filepath.Join(userHome, ".agents", "skills", skillName, "SKILL.md")); !os.IsNotExist(err) {
				t.Fatalf("expected %s/SKILL.md to be removed after uninstall", skillName)
			}
		}
		if _, err := os.Stat(filepath.Join(userHome, ".agents", "mcp.json")); !os.IsNotExist(err) {
			t.Fatal("expected ~/.agents/mcp.json to be removed after uninstall")
		}
	}

	// 5. Simulate T3 Code isolated Antigravity profile with 0-byte mcp_config.json while ~/.gemini/config has flowsk:
	//    `flowsk doctor --strict` must warn about the unsynced T3 profile until `flowsk install -p antigravity --yes` syncs it!
	t3CfgDir := filepath.Join(userHome, ".t3", "userdata", "providers", "antigravity", "ac0a3dfd", "config")
	if err := os.MkdirAll(t3CfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t3MCPFile := filepath.Join(t3CfgDir, "mcp_config.json")
	if err := os.WriteFile(t3MCPFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	agCfgDir := filepath.Join(userHome, ".gemini", "config")
	if err := os.MkdirAll(filepath.Join(agCfgDir, "skills", "flowsk-plan"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agCfgDir, "skills", "flowsk-dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(agCfgDir, "skills", "flowsk-review"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agCfgDir, "skills", "flowsk-plan", "SKILL.md"), skill.EmbeddedPlanContent(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agCfgDir, "skills", "flowsk-dev", "SKILL.md"), skill.EmbeddedDevContent(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agCfgDir, "skills", "flowsk-review", "SKILL.md"), skill.EmbeddedReviewContent(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agCfgDir, "mcp_config.json"), []byte(`{"mcpServers":{"flowsk":{"command":"/usr/local/bin/flowsk","args":["mcp","serve","--transport","stdio"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"doctor", "--home", userHome, "--strict", "--format", "human"})
		if err := root.ExecuteContext(context.Background()); err == nil {
			t.Fatalf("expected flowsk doctor --strict to warn on unsynced T3 Antigravity mcp_config.json, got nil\nout=%s", out.String())
		}
		if !strings.Contains(out.String(), "unsynced") {
			t.Fatalf("expected [mcp ! 1 unsynced] badge in doctor output, got:\n%s", out.String())
		}
	}
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"install", "--home", userHome, "--providers", "antigravity", "--mcp-command", "/usr/local/bin/flowsk", "--yes", "--format", "json"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("flowsk install -p antigravity --yes failed: %v", err)
		}
	}
	{
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"doctor", "--home", userHome, "--strict", "--format", "human"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("expected flowsk doctor --strict to pass after syncing T3 Antigravity profile, got %v\nout=%s", err, out.String())
		}
	}
}

func TestUpdateCommandGitHubStates(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "unpublished":
			http.NotFound(w, r)
		case "up_to_date":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"` + version.NormalizedTag() + `","html_url":"https://github.com/mindmain/flowsk/releases/tag/` + version.NormalizedTag() + `"}`))
		case "newer":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tag_name":"v9.9.0","html_url":"https://github.com/mindmain/flowsk/releases/tag/v9.9.0","published_at":"2026-12-01T00:00:00Z"}`))
		}
	}))
	defer srv.Close()

	env := newInMemoryEnv()

	for _, tc := range []struct {
		mode       string
		wantStatus string
		wantUpdate bool
	}{
		{mode: "unpublished", wantStatus: "unpublished", wantUpdate: false},
		{mode: "up_to_date", wantStatus: "up_to_date", wantUpdate: false},
		{mode: "newer", wantStatus: "update_available", wantUpdate: true},
	} {
		mode = tc.mode
		root := cli.NewRootCommand(env)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{"update", "--check", "--api-base", srv.URL, "--format", "json"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("flowsk update (%s) failed: %v", tc.mode, err)
		}
		var view cli.UpdateCheckView
		if err := json.Unmarshal(out.Bytes(), &view); err != nil {
			t.Fatalf("unmarshal UpdateCheckView (%s): %v", tc.mode, err)
		}
		if view.Status != tc.wantStatus || view.UpdateAvailable != tc.wantUpdate {
			t.Fatalf("mode=%s: got status=%q update=%t, want status=%q update=%t",
				tc.mode, view.Status, view.UpdateAvailable, tc.wantStatus, tc.wantUpdate)
		}
	}
}

func TestUpdateCommandOnlySkillOfflineAndLegacyCleanup(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))
	userHome := t.TempDir()
	env := newInMemoryEnv()

	// Detected tools without Flowsk skills installed must remain untouched.
	if err := os.MkdirAll(filepath.Join(userHome, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(userHome, ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Zero installed providers -> clean guidance message across JSON and human formats.
	{
		out, _, err := executeCLIRoot(t, env, "update", "--only-skill", "--home", userHome, "--format", "json")
		if err != nil {
			t.Fatalf("flowsk update --only-skill (none installed) failed: %v", err)
		}
		var view cli.SkillUpdateView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal SkillUpdateView: %v\nraw=%s", err, out)
		}
		if view.Status != "none_installed" || len(view.Items) != 0 {
			t.Fatalf("expected status=none_installed and 0 items, got %+v", view)
		}
		if !strings.Contains(view.Message, "No Flowsk skills are installed yet") {
			t.Fatalf("unexpected message: %q", view.Message)
		}

		humanOut, _, err := executeCLIRoot(t, env, "update", "--only-skill", "--home", userHome, "--format", "human")
		if err != nil {
			t.Fatalf("flowsk update --only-skill human failed: %v", err)
		}
		if !strings.Contains(humanOut, "FLOWSK SKILL UPDATE") || !strings.Contains(humanOut, "No Flowsk skills are installed yet") {
			t.Fatalf("unexpected human output:\n%s", humanOut)
		}
	}

	// 2. Seed Universal (~/.agents) with a legacy single `flowsk/SKILL.md` plus an outdated `flowsk-plan/SKILL.md`,
	//    and seed Claude (~/.claude) with a partial/outdated `flowsk-dev/SKILL.md`.
	legacyAgentsSkill := filepath.Join(userHome, ".agents", "skills", "flowsk", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(legacyAgentsSkill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyAgentsSkill, []byte("legacy single flowsk skill"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentsPlan := filepath.Join(userHome, ".agents", "skills", skill.SkillPlanName, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(agentsPlan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentsPlan, []byte("outdated plan skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	claudeDev := filepath.Join(userHome, ".claude", "skills", skill.SkillDevName, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(claudeDev), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeDev, []byte("outdated dev skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Offline refresh updates ONLY `agents` and `claude`, removes legacy `flowsk/SKILL.md`,
	// and never touches `codex` or `antigravity`.
	{
		out, _, err := executeCLIRoot(t, env, "update", "--only-skill", "--home", userHome, "--format", "json")
		if err != nil {
			t.Fatalf("flowsk update --only-skill failed: %v", err)
		}
		var view cli.SkillUpdateView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal SkillUpdateView: %v", err)
		}
		if view.Status != "updated" || view.UpdatedCount != 2 || view.UnchangedCount != 0 || len(view.Items) != 2 {
			t.Fatalf("expected 2 updated providers, got %+v", view)
		}
		if _, err := os.Stat(legacyAgentsSkill); !os.IsNotExist(err) {
			t.Fatalf("expected legacy %s to be deleted", legacyAgentsSkill)
		}
		if _, err := os.Stat(filepath.Join(userHome, ".codex", "skills")); !os.IsNotExist(err) {
			t.Fatal("expected unselected ~/.codex/skills NOT to be created")
		}
		if _, err := os.Stat(filepath.Join(userHome, ".gemini", "config", "skills")); !os.IsNotExist(err) {
			t.Fatal("expected unselected ~/.gemini/config/skills NOT to be created")
		}
		for _, provDir := range []string{filepath.Join(userHome, ".agents", "skills"), filepath.Join(userHome, ".claude", "skills")} {
			for _, sName := range []string{skill.SkillPlanName, skill.SkillDevName, skill.SkillReviewName} {
				if _, err := os.Stat(filepath.Join(provDir, sName, "SKILL.md")); err != nil {
					t.Fatalf("expected %s/%s/SKILL.md on disk: %v", provDir, sName, err)
				}
			}
		}
	}

	// 3. Re-running `--only-skill` reports all installed providers already up-to-date across formats.
	{
		out, _, err := executeCLIRoot(t, env, "update", "--only-skill", "--home", userHome, "--format", "json")
		if err != nil {
			t.Fatalf("second flowsk update --only-skill failed: %v", err)
		}
		var view cli.SkillUpdateView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal SkillUpdateView: %v", err)
		}
		if view.Status != "up_to_date" || view.UpdatedCount != 0 || view.UnchangedCount != 2 {
			t.Fatalf("expected up_to_date with 2 unchanged, got %+v", view)
		}

		for _, fmtName := range []string{"compact", "tsv", "jsonl", "md"} {
			fmtOut, _, fmtErr := executeCLIRoot(t, env, "update", "--only-skill", "--home", userHome, "--format", fmtName)
			if fmtErr != nil || strings.TrimSpace(fmtOut) == "" {
				t.Fatalf("--only-skill format %s failed: out=%q err=%v", fmtName, fmtOut, fmtErr)
			}
		}
	}
}

func TestUpdateCommandBareSelfUpdateAndTwoPhaseReexec(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))
	t.Setenv("FLOWSK_UPDATE_REEXEC", "")
	userHome := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "reexec-invocation.txt")
	env := newInMemoryEnv()

	// Seed an outdated skill in Universal (~/.agents) so in-process drift repair can also be verified.
	agentsDir := filepath.Join(userHome, ".agents", "skills")
	if err := os.MkdirAll(filepath.Join(agentsDir, skill.SkillDevName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, skill.SkillDevName, "SKILL.md"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a platform-executable mock "new flowsk" binary for the release archive.
	newBinaryPayload := buildMockReexecBinary(t, markerFile, "v99.0.0")
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	archiveName := fmt.Sprintf("flowsk_99.0.0_%s_%s%s", runtime.GOOS, runtime.GOARCH, ext)
	archiveBytes := buildReleaseArchiveForHost(t, archiveName, newBinaryPayload)
	sumBytes := sha256.Sum256(archiveBytes)
	archiveHex := hex.EncodeToString(sumBytes[:])

	var releaseMode = "newer"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/mindmain/flowsk/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			if releaseMode == "up_to_date" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name": version.NormalizedTag(),
					"html_url": "https://github.com/mindmain/flowsk/releases/tag/" + version.NormalizedTag(),
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v99.0.0",
				"html_url":     "https://github.com/mindmain/flowsk/releases/tag/v99.0.0",
				"published_at": "2026-12-17T12:00:00Z",
				"assets": []map[string]any{
					{"name": archiveName, "browser_download_url": srv.URL + "/dl/" + archiveName, "size": len(archiveBytes)},
					{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
				},
			})
		case "/dl/" + archiveName:
			_, _ = w.Write(archiveBytes)
		case "/dl/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", archiveHex, archiveName)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	execDir := t.TempDir()
	execName := "flowsk"
	if runtime.GOOS == "windows" {
		execName = "flowsk.exe"
	}
	execPath := filepath.Join(execDir, execName)
	if err := os.WriteFile(execPath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Bare `flowsk update` when binary is already up_to_date still repairs drifted skills in-process.
	releaseMode = "up_to_date"
	{
		out, _, err := executeCLIRoot(t, env, "update", "--api-base", srv.URL, "--exec-path", execPath, "--home", userHome, "--format", "json")
		if err != nil {
			t.Fatalf("flowsk update (up_to_date + skill drift) failed: %v", err)
		}
		var view cli.UpdateApplyView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal UpdateApplyView: %v\nraw=%s", err, out)
		}
		if view.Status != "up_to_date" || view.Updated || view.SkillRefreshedByNewBinary {
			t.Fatalf("unexpected UpdateApplyView on up_to_date: %+v", view)
		}
		if view.SkillRefresh == nil || view.SkillRefresh.Status != "updated" || view.SkillRefresh.UpdatedCount != 1 {
			t.Fatalf("expected in-process drift repair on agents, got %+v", view.SkillRefresh)
		}
	}

	// 2. Bare `flowsk update` with newer release replaces binary atomically AND re-execs `<new-binary> update --only-skill`.
	releaseMode = "newer"
	{
		out, _, err := executeCLIRoot(t, env, "update", "--api-base", srv.URL, "--exec-path", execPath, "--home", userHome, "--format", "json")
		if err != nil {
			t.Fatalf("flowsk update (self-update + re-exec) failed: %v", err)
		}
		var view cli.UpdateApplyView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal UpdateApplyView: %v\nraw=%s", err, out)
		}
		if !view.Updated || view.Status != "updated" || view.LatestVersion != "v99.0.0" {
			t.Fatalf("unexpected UpdateApplyView: %+v", view)
		}
		if !view.SkillRefreshedByNewBinary || view.SkillRefresh == nil || view.SkillRefresh.BinaryVersion != "v99.0.0" {
			t.Fatalf("expected phase-2 skill refresh from new binary, got %+v", view)
		}

		markerBytes, mErr := os.ReadFile(markerFile)
		if mErr != nil {
			t.Fatalf("expected newly installed binary to execute and write marker %q: %v", markerFile, mErr)
		}
		marker := string(markerBytes)
		if !strings.Contains(marker, "reexec=1") || !strings.Contains(marker, "update --only-skill --format json --home "+userHome) {
			t.Fatalf("unexpected phase-2 re-exec invocation details: %q", marker)
		}
	}

	// 3. Recursion guard (`FLOWSK_UPDATE_REEXEC=1`) prevents spawning another child even when --force reinstalls.
	_ = os.Remove(markerFile)
	t.Setenv("FLOWSK_UPDATE_REEXEC", "1")
	{
		out, _, err := executeCLIRoot(t, env, "update", "--force", "--api-base", srv.URL, "--exec-path", execPath, "--home", userHome, "--format", "human")
		if err != nil {
			t.Fatalf("flowsk update --force with recursion guard failed: %v", err)
		}
		if !strings.Contains(out, "FLOWSK UPDATE") || !strings.Contains(out, "v99.0.0") {
			t.Fatalf("unexpected human output:\n%s", out)
		}
		if _, err := os.Stat(markerFile); !os.IsNotExist(err) {
			t.Fatal("expected recursion guard FLOWSK_UPDATE_REEXEC=1 to suppress child re-exec")
		}
		for _, fmtName := range []string{"compact", "tsv", "jsonl", "md"} {
			fmtOut, _, fmtErr := executeCLIRoot(t, env, "update", "--force", "--api-base", srv.URL, "--exec-path", execPath, "--home", userHome, "--format", fmtName)
			if fmtErr != nil || strings.TrimSpace(fmtOut) == "" {
				t.Fatalf("update format %s failed: out=%q err=%v", fmtName, fmtOut, fmtErr)
			}
		}
	}
}

type mockDockerUpgraderManager struct {
	*mockDockerManager
	upgradeCalls []cli.DockerUpgradeInput
	upgradeFn    func(ctx context.Context, in cli.DockerUpgradeInput) (cli.DockerUpgradeView, error)
}

func (m *mockDockerUpgraderManager) Upgrade(ctx context.Context, in cli.DockerUpgradeInput) (cli.DockerUpgradeView, error) {
	m.upgradeCalls = append(m.upgradeCalls, in)
	if m.upgradeFn != nil {
		return m.upgradeFn(ctx, in)
	}
	return cli.DockerUpgradeView{}, nil
}

func TestUpdateCommandDockerProfilesAndFlagValidation(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	cfgFile := filepath.Join(flowskHome, "config.yaml")

	mgr := &mockDockerUpgraderManager{
		mockDockerManager: &mockDockerManager{},
		upgradeFn: func(_ context.Context, in cli.DockerUpgradeInput) (cli.DockerUpgradeView, error) {
			newTag := in.NewTag
			if newTag == "" {
				newTag = "v1.4.0"
			}
			snapID := ""
			if in.TakePreUpgradeSnapshot && in.DBDriver == "sqlite" {
				snapID = "snap-pre-upgrade-001"
			}
			return cli.DockerUpgradeView{
				Profile:     in.Profile,
				ComposeDir:  in.ComposeDir,
				Image:       in.Image,
				PreviousTag: "v1.2.0",
				NewTag:      newTag,
				DBDriver:    in.DBDriver,
				SnapshotID:  snapID,
				InstanceID:  "01941234-5678-7000-8000-000000000abc",
				ServerURL:   "http://127.0.0.1:8080",
				DryRun:      in.DryRun,
			}, nil
		},
	}
	deps := &mockDockerDeps{Dependencies: cli.DefaultDependencies(), mgr: mgr}

	// 1. Validation errors for mutually exclusive and invalid flag combinations.
	for _, badArgs := range [][]string{
		{"update", "--check", "--only-skill"},
		{"update", "--check", "--docker"},
		{"update", "--only-skill", "--docker"},
		{"update", "extra-arg"},
		{"update", "--local-image"},
		{"update", "--dry-run"},
		{"update", "--check", "--force"},
		{"update", "--only-skill", "--version", "v1.2.0"},
		{"update", "--docker", "--version", "bad/tag"},
	} {
		if _, _, err := executeCLIRoot(t, deps, badArgs...); err == nil {
			t.Fatalf("expected error for invalid args %v, got nil", badArgs)
		}
	}

	// 2. No Docker profiles registered -> actionable error.
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "update", "--docker"); err == nil || !strings.Contains(err.Error(), "no Docker profiles registered") {
		t.Fatalf("expected missing docker profile error, got %v", err)
	}

	// 3. Single sqlite docker profile alongside an active local profile -> auto-selects sqlite docker profile,
	//    requests pre-upgrade snapshot, and persists updated tag & instance_id into config.yaml.
	stagingDir := filepath.Join(flowskHome, "docker", "staging")
	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		Workspace:     "default",
		ActiveProfile: "work-local",
		Profiles: map[string]config.ProfileConfig{
			"work-local": {
				Kind:   config.ProfileKindLocal,
				DBPath: filepath.Join(flowskHome, "flowsk.db"),
			},
			"staging": {
				Kind:      config.ProfileKindDocker,
				ServerURL: "http://127.0.0.1:8080",
				AuthToken: "tok_secret_123",
				Docker: &config.DockerProfileMeta{
					Image:         "ghcr.io/mindmain/flowsk",
					Tag:           "v1.2.0",
					ContainerName: "flowsk-staging-server",
					StackPrefix:   "flowsk-staging",
					ComposeDir:    stagingDir,
					Port:          8080,
					DBDriver:      "sqlite",
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	{
		out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "json", "update", "--docker")
		if err != nil {
			t.Fatalf("flowsk update --docker (sole sqlite profile) failed: %v", err)
		}
		var view cli.DockerUpdateView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal DockerUpdateView: %v", err)
		}
		if view.Profile != "staging" || view.NewTag != "v1.4.0" || view.SnapshotID != "snap-pre-upgrade-001" || view.Status != "updated" {
			t.Fatalf("unexpected DockerUpdateView: %+v", view)
		}
		if len(mgr.upgradeCalls) != 1 || !mgr.upgradeCalls[0].TakePreUpgradeSnapshot || mgr.upgradeCalls[0].AuthToken != "tok_secret_123" {
			t.Fatalf("expected TakePreUpgradeSnapshot=true for sqlite, got %+v", mgr.upgradeCalls)
		}

		saved, err := config.LoadProfileStore(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Profiles["staging"].Docker.Tag != "v1.4.0" || saved.Profiles["staging"].InstanceID != "01941234-5678-7000-8000-000000000abc" {
			t.Fatalf("expected config.yaml updated with new tag and instance_id, got %+v", saved.Profiles["staging"])
		}
		if saved.ActiveProfile != "work-local" {
			t.Fatalf("expected ActiveProfile preserved, got %q", saved.ActiveProfile)
		}
	}

	// 4. Multiple docker profiles: disambiguation error when ambiguous, positional & --profile selection for postgres,
	//    and --dry-run preserves config.yaml.
	prodDir := filepath.Join(flowskHome, "docker", "prod")
	store, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	store.Profiles["prod"] = config.ProfileConfig{
		Kind:      config.ProfileKindDocker,
		ServerURL: "http://127.0.0.1:8090",
		Docker: &config.DockerProfileMeta{
			Image:      "ghcr.io/mindmain/flowsk",
			Tag:        "v1.2.0",
			ComposeDir: prodDir,
			Port:       8090,
			DBDriver:   "postgres",
		},
	}
	if err := config.SaveProfileStore(cfgFile, store); err != nil {
		t.Fatal(err)
	}

	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "update", "--docker"); err == nil || !strings.Contains(err.Error(), "multiple Docker profiles") {
		t.Fatalf("expected disambiguation error when multiple docker profiles exist, got %v", err)
	}

	// Dry-run pinned version on positional `prod` must not mutate config.yaml.
	{
		out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "human", "update", "--docker", "prod", "--version", "v1.5.0", "--dry-run")
		if err != nil {
			t.Fatalf("flowsk update --docker prod --dry-run failed: %v", err)
		}
		if !strings.Contains(out, "FLOWSK DOCKER UPDATE") || !strings.Contains(out, "DRY-RUN") || !strings.Contains(out, "v1.5.0") {
			t.Fatalf("unexpected dry-run human output:\n%s", out)
		}
		afterDry, err := config.LoadProfileStore(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		if afterDry.Profiles["prod"].Docker.Tag != "v1.2.0" {
			t.Fatalf("expected dry-run NOT to mutate prod tag in config.yaml, got %q", afterDry.Profiles["prod"].Docker.Tag)
		}
	}

	// Real upgrade via `--profile prod` sets TakePreUpgradeSnapshot=false (postgres) and updates config.yaml.
	{
		out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "compact", "update", "--docker", "--profile", "prod", "--version", "v1.5.0", "--local-image")
		if err != nil {
			t.Fatalf("flowsk update --docker --profile prod failed: %v", err)
		}
		if !strings.Contains(out, "docker_update profile=prod status=updated") || !strings.Contains(out, "new=v1.5.0") {
			t.Fatalf("unexpected compact output:\n%s", out)
		}
		lastCall := mgr.upgradeCalls[len(mgr.upgradeCalls)-1]
		if lastCall.Profile != "prod" || lastCall.TakePreUpgradeSnapshot || !lastCall.LocalImage || lastCall.NewTag != "v1.5.0" {
			t.Fatalf("unexpected Upgrade call for postgres profile: %+v", lastCall)
		}
		afterProd, err := config.LoadProfileStore(cfgFile)
		if err != nil {
			t.Fatal(err)
		}
		if afterProd.Profiles["prod"].Docker.Tag != "v1.5.0" {
			t.Fatalf("expected prod tag updated to v1.5.0, got %q", afterProd.Profiles["prod"].Docker.Tag)
		}
		for _, fmtName := range []string{"tsv", "jsonl", "md"} {
			fmtOut, _, fmtErr := executeCLIRoot(t, deps, "--config", cfgFile, "--format", fmtName, "update", "--docker", "prod", "--dry-run")
			if fmtErr != nil || strings.TrimSpace(fmtOut) == "" {
				t.Fatalf("update --docker format %s failed: out=%q err=%v", fmtName, fmtOut, fmtErr)
			}
		}
	}
}

func TestUpdateCommandDockerEmptyDBDriverAndForcePropagation(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	cfgFile := filepath.Join(flowskHome, "config.yaml")
	composeDir := filepath.Join(flowskHome, "docker", "legacy")

	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		Workspace:     "default",
		ActiveProfile: "legacy",
		Profiles: map[string]config.ProfileConfig{
			"legacy": {
				Kind:      config.ProfileKindDocker,
				ServerURL: "http://127.0.0.1:8080",
				Docker: &config.DockerProfileMeta{
					Image:      "ghcr.io/mindmain/flowsk",
					Tag:        "v1.4.0",
					ComposeDir: composeDir,
					Port:       8080,
					DBDriver:   "", // omitted in older config.yaml; defaults to sqlite
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	mgr := &mockDockerUpgraderManager{
		mockDockerManager: &mockDockerManager{},
		upgradeFn: func(_ context.Context, in cli.DockerUpgradeInput) (cli.DockerUpgradeView, error) {
			snapID := ""
			if in.Force && in.TakePreUpgradeSnapshot {
				snapID = "snap-forced-001"
			}
			return cli.DockerUpgradeView{
				Profile:       in.Profile,
				ComposeDir:    in.ComposeDir,
				Image:         in.Image,
				PreviousTag:   "v1.4.0",
				NewTag:        "v1.4.0",
				DBDriver:      "sqlite",
				SnapshotID:    snapID,
				ServerURL:     "http://127.0.0.1:8080",
				AlreadyLatest: true,
			}, nil
		},
	}
	deps := &mockDockerDeps{Dependencies: cli.DefaultDependencies(), mgr: mgr}

	// 1. Without --force: empty DBDriver still passes TakePreUpgradeSnapshot=true, Force=false,
	//    and AlreadyLatest reports up_to_date.
	{
		out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "json", "update", "--docker")
		if err != nil {
			t.Fatalf("flowsk update --docker (empty db_driver) failed: %v", err)
		}
		var view cli.DockerUpdateView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal DockerUpdateView: %v", err)
		}
		if view.Status != "up_to_date" || !view.AlreadyLatest || view.DBDriver != "sqlite" {
			t.Fatalf("unexpected DockerUpdateView without --force: %+v", view)
		}
		if len(mgr.upgradeCalls) != 1 || !mgr.upgradeCalls[0].TakePreUpgradeSnapshot || mgr.upgradeCalls[0].Force {
			t.Fatalf("expected TakePreUpgradeSnapshot=true and Force=false when DBDriver==\"\", got %+v", mgr.upgradeCalls)
		}

		humanOut, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "human", "update", "--docker")
		if err != nil {
			t.Fatalf("flowsk update --docker human failed: %v", err)
		}
		if !strings.Contains(humanOut, "UP TO DATE") {
			t.Fatalf("expected UP TO DATE in human output without --force, got:\n%s", humanOut)
		}
	}

	// 2. With --force: propagates Force=true + TakePreUpgradeSnapshot=true and reports updated even when AlreadyLatest=true.
	{
		out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "json", "update", "--docker", "--force")
		if err != nil {
			t.Fatalf("flowsk update --docker --force failed: %v", err)
		}
		var view cli.DockerUpdateView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatalf("unmarshal DockerUpdateView: %v", err)
		}
		if view.Status != "updated" || view.SnapshotID != "snap-forced-001" {
			t.Fatalf("expected Status=updated and SnapshotID on --force, got %+v", view)
		}
		lastCall := mgr.upgradeCalls[len(mgr.upgradeCalls)-1]
		if !lastCall.Force || !lastCall.TakePreUpgradeSnapshot {
			t.Fatalf("expected Force=true and TakePreUpgradeSnapshot=true, got %+v", lastCall)
		}

		humanOut, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "human", "update", "--docker", "--force")
		if err != nil {
			t.Fatalf("flowsk update --docker --force human failed: %v", err)
		}
		if !strings.Contains(humanOut, "UPDATED") || strings.Contains(humanOut, "UP TO DATE") {
			t.Fatalf("expected UPDATED badge (not UP TO DATE) in human output with --force, got:\n%s", humanOut)
		}
	}
}

func buildMockReexecBinary(t *testing.T, markerFile, binaryVersion string) []byte {
	t.Helper()
	payload := cli.SkillUpdateView{
		BinaryVersion:  binaryVersion,
		EmbeddedSHA256: skill.EmbeddedHash(),
		Status:         "up_to_date",
		UnchangedCount: 1,
		Items: []cli.SkillUpdateItemView{
			{
				ProviderID:   skill.ProviderAgents,
				ProviderName: "Universal Agents (~/.agents)",
				SkillPath:    "~/.agents/skills/flowsk-{plan,dev,review}/SKILL.md",
				Action:       "unchanged",
				SHA256:       skill.EmbeddedHash(),
			},
		},
		Message: "Skills verified by " + binaryVersion + ".",
	}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS == "windows" {
		srcDir := t.TempDir()
		srcFile := filepath.Join(srcDir, "main.go")
		outExe := filepath.Join(srcDir, "flowsk.exe")
		code := fmt.Sprintf(`package main
import (
	"fmt"
	"os"
	"strings"
)
func main() {
	_ = os.WriteFile(%q, []byte("reexec="+os.Getenv("FLOWSK_UPDATE_REEXEC")+"\n"+strings.Join(os.Args[1:], " ")), 0o600)
	fmt.Println(%q)
}
`, markerFile, string(jsonBytes))
		if err := os.WriteFile(srcFile, []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("go", "build", "-o", outExe, srcFile)
		if out, bErr := cmd.CombinedOutput(); bErr != nil {
			t.Fatalf("compile mock windows reexec helper: %v\n%s", bErr, out)
		}
		data, rErr := os.ReadFile(outExe)
		if rErr != nil {
			t.Fatal(rErr)
		}
		return data
	}

	script := fmt.Sprintf("#!/bin/sh\nprintf 'reexec=%%s\\n%%s\\n' \"$FLOWSK_UPDATE_REEXEC\" \"$*\" > %q\nprintf '%%s\\n' %q\n",
		markerFile, string(jsonBytes))
	return []byte(script)
}

func buildReleaseArchiveForHost(t *testing.T, archiveName string, binBytes []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if strings.HasSuffix(archiveName, ".zip") {
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: "flowsk.exe", Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(binBytes); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name:     "flowsk",
		Mode:     0o755,
		Size:     int64(len(binBytes)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
