// File skill_test.go verifies embedded SKILL.md integrity, SHA-256 hash
// determinism, Universal (~/.agents) provider defaults, atomic skill install/uninstall,
// non-destructive JSON/TOML MCP install/uninstall (including symlink preservation),
// and semver comparison.
package skill_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/skill"
	"github.com/mindmain/flowsk/internal/version"
)

func TestEmbeddedSkillIntegrityAndContent(t *testing.T) {
	planMD := skill.EmbeddedPlanMarkdown()
	devMD := skill.EmbeddedDevMarkdown()
	reviewMD := skill.EmbeddedReviewMarkdown()
	if len(planMD) < 200 || len(devMD) < 200 || len(reviewMD) < 200 {
		t.Fatalf("embedded skill docs unexpectedly short: plan=%d dev=%d review=%d", len(planMD), len(devMD), len(reviewMD))
	}
	for _, required := range []string{
		"name: flowsk-plan",
		"description:",
		"flowsk_digest",
		"flowsk_search",
		"flowsk_execute",
		"flowsk.goals.bundle",
		"flowsk.questions.ask",
		"flowsk.questions.search",
		"flowsk.questions.list",
		"flowsk.questions.linkTask",
		"flowsk.questions.submit",
		"flowsk.questions.answer",
		"submitted",
		"single_select",
		"multi_select",
		"Search-Before-Ask",
		"flowsk-review",
		"externalId",
		"upsertExternal",
		"markPlanCompleted",
		"git branch --show-current",
		"all_branches",
		"allBranches",
		"main",
		"master",
		"dev",
		"develop",
		"N:1",
		"--branch",
		"--all-branches",
	} {
		if !strings.Contains(planMD, required) {
			t.Fatalf("embedded flowsk-plan/SKILL.md missing required token %q", required)
		}
	}
	for _, required := range []string{
		"name: flowsk-dev",
		"description:",
		"flowsk_digest",
		"flowsk_search",
		"flowsk_execute",
		"flowsk.goals.bundle",
		"flowsk.questions.ask",
		"flowsk.questions.search",
		"flowsk.questions.linkTask",
		"flowsk.questions.submit",
		"submitted",
		"task.questions",
		"single_select",
		"multi_select",
		"Search-Before-Ask",
		"flowsk-review",
		"in_review",
		"externalId",
		"git branch --show-current",
		"all_branches",
		"allBranches",
		"main",
		"master",
		"dev",
		"develop",
		"--branch",
		"--all-branches",
	} {
		if !strings.Contains(devMD, required) {
			t.Fatalf("embedded flowsk-dev/SKILL.md missing required token %q", required)
		}
	}
	for _, required := range []string{
		"name: flowsk-review",
		"description:",
		"flowsk_digest",
		"flowsk_search",
		"flowsk_execute",
		"flowsk.goals.bundle",
		"flowsk.tasks.get",
		"flowsk.questions.list",
		"flowsk.questions.search",
		"flowsk.questions.linkTask",
		"flowsk.questions.submit",
		"submitted",
		"flowsk.questions.ask",
		"single_select",
		"multi_select",
		"Search-Before-Ask",
		"flowsk.tasks.comment",
		"flowsk.tasks.done",
		"flowsk.tasks.move",
		"flowsk.tasks.release",
		"in_review",
		"in_progress",
		"git branch --show-current",
		"all_branches",
		"allBranches",
		"main",
		"master",
		"dev",
		"develop",
		"--branch",
		"--all-branches",
	} {
		if !strings.Contains(reviewMD, required) {
			t.Fatalf("embedded flowsk-review/SKILL.md missing required token %q", required)
		}
	}

	if got, want := skill.EmbeddedReviewHash(), skill.ComputeHash(skill.EmbeddedReviewContent()); got != want || len(got) != 64 {
		t.Fatalf("EmbeddedReviewHash mismatch: got %q want %q", got, want)
	}
	if !bytes.Equal(skill.EmbeddedReviewContent(), []byte(reviewMD)) {
		t.Fatal("EmbeddedReviewContent and EmbeddedReviewMarkdown diverged")
	}

	cat := skill.Catalog()
	wantOrder := []string{skill.SkillPlanName, skill.SkillDevName, skill.SkillReviewName}
	if len(cat) != len(wantOrder) {
		t.Fatalf("expected %d skills in Catalog(), got %d (%+v)", len(wantOrder), len(cat), cat)
	}
	for i, wantName := range wantOrder {
		entry := cat[i]
		if entry.Name != wantName {
			t.Fatalf("Catalog()[%d].Name = %q, want %q", i, entry.Name, wantName)
		}
		if strings.TrimSpace(entry.Description) == "" {
			t.Fatalf("Catalog()[%d] (%s) missing Description", i, entry.Name)
		}
		if len(entry.Content) < 200 || len(entry.Hash) != 64 || entry.Hash != skill.ComputeHash(entry.Content) {
			t.Fatalf("Catalog()[%d] (%s) invalid content/hash: len=%d hash=%q", i, entry.Name, len(entry.Content), entry.Hash)
		}
	}

	// Mutating returned Catalog() bytes must not corrupt subsequent reads.
	cat[0].Content[0] = 'X'
	if fresh := skill.Catalog(); fresh[0].Content[0] == 'X' {
		t.Fatal("Catalog() returned aliased byte slice instead of defensive copy")
	}

	// ComputeCatalogHash must be deterministic across key insertion order and CRLF line endings,
	// and match EmbeddedHash().
	mapA := map[string][]byte{
		skill.SkillPlanName:   skill.EmbeddedPlanContent(),
		skill.SkillDevName:    skill.EmbeddedDevContent(),
		skill.SkillReviewName: skill.EmbeddedReviewContent(),
	}
	mapB := map[string][]byte{
		skill.SkillReviewName: []byte(strings.ReplaceAll(reviewMD, "\n", "\r\n")),
		skill.SkillDevName:    []byte(strings.ReplaceAll(devMD, "\n", "\r\n")),
		skill.SkillPlanName:   []byte(strings.ReplaceAll(planMD, "\n", "\r\n")),
	}
	hashA := skill.ComputeCatalogHash(mapA)
	hashB := skill.ComputeCatalogHash(mapB)
	hash := skill.EmbeddedHash()
	if len(hash) != 64 || hash != hashA || hashA != hashB {
		t.Fatalf("hash determinism failed: embedded=%q mapA=%q mapB=%q", hash, hashA, hashB)
	}
	partialHash := skill.ComputeCatalogHash(map[string][]byte{
		skill.SkillPlanName: skill.EmbeddedPlanContent(),
		skill.SkillDevName:  skill.EmbeddedDevContent(),
	})
	if partialHash == hash {
		t.Fatal("expected partial catalog hash (missing flowsk-review) to differ from full EmbeddedHash()")
	}

	// Backward-compatible 2-skill ComputeBundleHash and combined EmbeddedMarkdown remain valid.
	bundleHash := skill.ComputeBundleHash(skill.EmbeddedPlanContent(), skill.EmbeddedDevContent())
	if len(bundleHash) != 64 {
		t.Fatalf("expected 64-char ComputeBundleHash, got %q", bundleHash)
	}
	combinedMD := skill.EmbeddedMarkdown()
	for _, wantName := range wantOrder {
		if !strings.Contains(combinedMD, "name: "+wantName) {
			t.Fatalf("EmbeddedMarkdown() missing %q", wantName)
		}
	}
	if got := skill.ShortHash(hash); len(got) != 12 {
		t.Fatalf("expected 12-char short hash, got %q", got)
	}
}

func TestSupportedProvidersOrderUniversalFirstWithMCP(t *testing.T) {
	home := t.TempDir()
	providers, err := skill.SupportedProviders(home)
	if err != nil {
		t.Fatalf("SupportedProviders: %v", err)
	}
	if len(providers) == 0 || providers[0].ID != skill.ProviderAgents {
		t.Fatalf("expected Universal Agents (%q) at index 0, got %+v", skill.ProviderAgents, providers)
	}
	if !providers[0].SupportsMCP() || providers[0].MCPConfigPath != filepath.Join(home, ".agents", "mcp.json") {
		t.Fatalf("expected Universal Agents (~/.agents) to manage ~/.agents/mcp.json, got %+v", providers[0])
	}
	if !strings.Contains(providers[0].SkillFilePath, "flowsk-{plan,dev,review}") {
		t.Fatalf("expected SkillFilePath pattern to include flowsk-{plan,dev,review}, got %q", providers[0].SkillFilePath)
	}
}

func TestInstallInspectAndUninstallSkillLifecycle(t *testing.T) {
	home := t.TempDir()
	// Create a sibling skill in ~/.agents/skills/other to verify uninstall never touches siblings.
	siblingDir := filepath.Join(home, ".agents", "skills", "other-skill")
	if err := os.MkdirAll(siblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingDir, "SKILL.md"), []byte("# sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	targets, err := skill.ResolveProvidersByIDs(home, []string{"agents"})
	if err != nil || len(targets) != 1 {
		t.Fatalf("ResolveProvidersByIDs failed: %v (%d)", err, len(targets))
	}
	agentsTarget := targets[0]
	if len(agentsTarget.SkillPaths) != 3 || agentsTarget.SkillReviewFilePath == "" {
		t.Fatalf("expected 3 populated SkillPaths and SkillReviewFilePath, got %+v", agentsTarget)
	}

	first, err := skill.InstallToProvider(agentsTarget)
	if err != nil {
		t.Fatalf("InstallToProvider (first): %v", err)
	}
	if first.Action != "installed" || first.SHA256 != skill.EmbeddedHash() {
		t.Fatalf("unexpected first install result: %+v", first)
	}

	for _, skillPath := range []string{
		agentsTarget.SkillPlanFilePath,
		agentsTarget.SkillDevFilePath,
		agentsTarget.SkillReviewFilePath,
	} {
		if _, statErr := os.Stat(skillPath); statErr != nil {
			t.Fatalf("expected installed skill at %s: %v", skillPath, statErr)
		}
	}

	after := skill.InspectProvider(agentsTarget)
	if !after.Installed || !after.UpToDate || after.InstalledHash != skill.EmbeddedHash() {
		t.Fatalf("expected up-to-date skill after install, got %+v", after)
	}
	if !slices.Equal(after.InstalledSkills, []string{skill.SkillPlanName, skill.SkillDevName, skill.SkillReviewName}) || len(after.MissingSkills) != 0 {
		t.Fatalf("unexpected InstalledSkills/MissingSkills: %+v", after)
	}

	// Idempotent second install should report "unchanged".
	second, err := skill.InstallToProvider(agentsTarget)
	if err != nil {
		t.Fatalf("InstallToProvider (second): %v", err)
	}
	if second.Action != "unchanged" {
		t.Fatalf("expected unchanged on second install, got %+v", second)
	}

	// Partial-missing detection: remove flowsk-review/SKILL.md -> Installed=true, UpToDate=false.
	if err := os.Remove(agentsTarget.SkillReviewFilePath); err != nil {
		t.Fatal(err)
	}
	partial := skill.InspectProvider(agentsTarget)
	if !partial.Installed || partial.UpToDate || partial.InstalledHash == skill.EmbeddedHash() {
		t.Fatalf("expected Installed=true, UpToDate=false when flowsk-review is missing, got %+v", partial)
	}
	if !slices.Equal(partial.MissingSkills, []string{skill.SkillReviewName}) {
		t.Fatalf("expected MissingSkills=[%s], got %+v", skill.SkillReviewName, partial.MissingSkills)
	}
	restored, err := skill.InstallToProvider(agentsTarget)
	if err != nil {
		t.Fatalf("InstallToProvider (restore missing flowsk-review): %v", err)
	}
	if restored.Action != "updated" || restored.PreviousSHA256 == "" || restored.SHA256 != skill.EmbeddedHash() {
		t.Fatalf("expected updated action when restoring missing flowsk-review, got %+v", restored)
	}

	// Tamper with installed flowsk-plan/SKILL.md and flowsk-review/SKILL.md to verify stale detection across catalog skills.
	if err := os.WriteFile(agentsTarget.SkillPlanFilePath, []byte("# outdated plan skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered := skill.InspectProvider(agentsTarget)
	if !tampered.Installed || tampered.UpToDate {
		t.Fatalf("expected outdated detection after tampering plan skill, got %+v", tampered)
	}

	updated, err := skill.InstallToProvider(agentsTarget)
	if err != nil {
		t.Fatalf("InstallToProvider (update): %v", err)
	}
	if updated.Action != "updated" || updated.PreviousSHA256 == "" || updated.SHA256 != skill.EmbeddedHash() {
		t.Fatalf("expected updated action with previous hash, got %+v", updated)
	}

	if err := os.WriteFile(agentsTarget.SkillReviewFilePath, []byte("# outdated review skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tamperedReview := skill.InspectProvider(agentsTarget)
	if !tamperedReview.Installed || tamperedReview.UpToDate {
		t.Fatalf("expected outdated detection after tampering review skill, got %+v", tamperedReview)
	}
	if _, err := skill.InstallToProvider(agentsTarget); err != nil {
		t.Fatalf("InstallToProvider (update review): %v", err)
	}

	// Uninstall removes all catalog SKILL.md files and their empty folders while keeping sibling-skill intact!
	unres, err := skill.UninstallFromProvider(agentsTarget)
	if err != nil || unres.Action != "removed" {
		t.Fatalf("UninstallFromProvider: res=%+v err=%v", unres, err)
	}
	for _, skillPath := range []string{
		agentsTarget.SkillPlanFilePath,
		agentsTarget.SkillDevFilePath,
		agentsTarget.SkillReviewFilePath,
	} {
		if _, err := os.Stat(filepath.Dir(skillPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected empty skill directory %s to be removed, stat err=%v", filepath.Dir(skillPath), err)
		}
	}
	if _, err := os.Stat(filepath.Join(siblingDir, "SKILL.md")); err != nil {
		t.Fatalf("expected sibling skill to remain untouched: %v", err)
	}

	// Second uninstall is idempotent ("not_found").
	unres2, err := skill.UninstallFromProvider(agentsTarget)
	if err != nil || unres2.Action != "not_found" {
		t.Fatalf("expected second UninstallFromProvider action=not_found, got %+v err=%v", unres2, err)
	}
}

func TestInstallAndUninstallMCPJSONSymlinkAndTOMLPreservation(t *testing.T) {
	home := t.TempDir()

	// 1. Universal (~/.agents/mcp.json) starts non-existent -> created on install, deleted cleanly on uninstall!
	// 2. Antigravity JSON config (~/.gemini/config/mcp_config.json) via symbolic link -> ~/dotfiles/mcp_config.json
	sharedDir := filepath.Join(home, "dotfiles")
	agConfigDir := filepath.Join(home, ".gemini", "config")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realSharedJSON := filepath.Join(sharedDir, "mcp_config.json")
	initialJSON := `{"theme":"dark","mcpServers":{"StitchMCP":{"command":"stitch","args":["serve"]}}}` + "\n"
	if err := os.WriteFile(realSharedJSON, []byte(initialJSON), 0o640); err != nil {
		t.Fatal(err)
	}
	symlinkJSON := filepath.Join(agConfigDir, "mcp_config.json")
	if err := os.Symlink(realSharedJSON, symlinkJSON); err != nil {
		t.Fatal(err)
	}

	// 3. Codex TOML config with comments, other servers, and nested env table.
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexTOMLPath := filepath.Join(codexDir, "config.toml")
	initialTOML := "# User Codex settings\nmodel = \"gpt-5\"\n\n[mcp_servers.crwai]\ncommand = \"crwai\"\n\n[mcp_servers.crwai.env]\nMODE = \"prod\"\n"
	if err := os.WriteFile(codexTOMLPath, []byte(initialTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// "universal" alias must map strictly to "agents" (~/.agents/mcp.json), NOT all providers!
	uniOnly, err := skill.ResolveMCPProvidersByIDs(home, []string{"universal"})
	if err != nil || len(uniOnly) != 1 || uniOnly[0].ID != skill.ProviderAgents {
		t.Fatalf("expected 'universal' to resolve strictly to 'agents', got %+v err=%v", uniOnly, err)
	}

	mcpTargets, err := skill.ResolveMCPProvidersByIDs(home, []string{"agents", "antigravity", "codex"})
	if err != nil || len(mcpTargets) != 3 {
		t.Fatalf("ResolveMCPProvidersByIDs: got %d (%+v) err=%v", len(mcpTargets), mcpTargets, err)
	}

	for _, target := range mcpTargets {
		res, err := skill.InstallMCPToProvider(target, "/opt/bin/flowsk")
		if err != nil || res.Action != "installed" {
			t.Fatalf("InstallMCPToProvider(%s): res=%+v err=%v", target.ID, res, err)
		}
		again, err := skill.InstallMCPToProvider(target, "/opt/bin/flowsk")
		if err != nil || again.Action != "unchanged" {
			t.Fatalf("InstallMCPToProvider(%s, second): res=%+v err=%v", target.ID, again, err)
		}
		upd, err := skill.InstallMCPToProvider(target, "/usr/local/bin/flowsk")
		if err != nil || upd.Action != "updated" {
			t.Fatalf("InstallMCPToProvider(%s, update): res=%+v err=%v", target.ID, upd, err)
		}
	}

	// Verify Antigravity symlink remained a symlink and unrelated keys survived.
	linfo, err := os.Lstat(symlinkJSON)
	if err != nil || (linfo.Mode()&os.ModeSymlink) == 0 {
		t.Fatalf("expected %s to remain a symlink, got mode=%v err=%v", symlinkJSON, linfo.Mode(), err)
	}

	// Now UNINSTALL MCP from all 3 targets and verify clean non-destructive removal!
	for _, target := range mcpTargets {
		ures, err := skill.UninstallMCPFromProvider(target)
		if err != nil || ures.Action != "removed" {
			t.Fatalf("UninstallMCPFromProvider(%s): res=%+v err=%v", target.ID, ures, err)
		}
		ures2, err := skill.UninstallMCPFromProvider(target)
		if err != nil || ures2.Action != "not_found" {
			t.Fatalf("UninstallMCPFromProvider(%s, second): res=%+v err=%v", target.ID, ures2, err)
		}
	}

	// Standalone ~/.agents/mcp.json had only flowsk -> should be removed completely!
	if _, err := os.Stat(filepath.Join(home, ".agents", "mcp.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty standalone ~/.agents/mcp.json to be deleted on uninstall, stat err=%v", err)
	}

	// Antigravity symlink must STILL be a symlink and StitchMCP + theme='dark' must still be intact!
	linfoAfter, err := os.Lstat(symlinkJSON)
	if err != nil || (linfoAfter.Mode()&os.ModeSymlink) == 0 {
		t.Fatalf("expected %s to remain a symlink after uninstall, got mode=%v err=%v", symlinkJSON, linfoAfter.Mode(), err)
	}
	afterJSONBytes, err := os.ReadFile(realSharedJSON)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(afterJSONBytes, &parsed); err != nil {
		t.Fatalf("post-uninstall JSON invalid: %v\n%s", err, string(afterJSONBytes))
	}
	if parsed["theme"] != "dark" {
		t.Fatalf("expected theme='dark' preserved after uninstall, got %v", parsed["theme"])
	}
	servers, _ := parsed["mcpServers"].(map[string]any)
	if _, ok := servers["StitchMCP"]; !ok {
		t.Fatalf("expected StitchMCP preserved after uninstall, got %+v", servers)
	}
	if _, ok := servers["flowsk"]; ok {
		t.Fatalf("expected flowsk removed from mcpServers, got %+v", servers)
	}

	// Codex TOML must retain comments and crwai while having zero flowsk references!
	afterTOMLBytes, err := os.ReadFile(codexTOMLPath)
	if err != nil {
		t.Fatal(err)
	}
	afterTOML := string(afterTOMLBytes)
	if strings.Contains(afterTOML, "flowsk") {
		t.Fatalf("expected flowsk removed from Codex TOML, got:\n%s", afterTOML)
	}
	for _, want := range []string{"# User Codex settings", "[mcp_servers.crwai]", "[mcp_servers.crwai.env]"} {
		if !strings.Contains(afterTOML, want) {
			t.Fatalf("expected %q preserved after TOML uninstall, got:\n%s", want, afterTOML)
		}
	}
}

func TestVersionCompareSemver(t *testing.T) {
	if c, ok := version.CompareSemver("v0.2.0", "0.2.0"); !ok || c != 0 {
		t.Fatalf("expected v0.2.0 == 0.2.0, got c=%d ok=%t", c, ok)
	}
	if c, ok := version.CompareSemver("v0.2.0", "v0.3.0"); !ok || c >= 0 {
		t.Fatalf("expected v0.2.0 < v0.3.0, got c=%d ok=%t", c, ok)
	}
	if c, ok := version.CompareSemver("v1.0.0-rc.1", "v1.0.0"); !ok || c >= 0 {
		t.Fatalf("expected prerelease < stable, got c=%d ok=%t", c, ok)
	}
	if c, ok := version.CompareSemver("v1.0.0-alpha.2", "v1.0.0-alpha.10"); !ok || c >= 0 {
		t.Fatalf("expected v1.0.0-alpha.2 < v1.0.0-alpha.10, got c=%d ok=%t", c, ok)
	}
}

func TestTOMLPreservesUserKeysAndIgnoresMultilineFakeHeaders(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tomlPath := filepath.Join(codexDir, "config.toml")
	initial := strings.Join([]string{
		`model = "gpt-5"`,
		`instructions = """`,
		`[mcp_servers.flowsk]`,
		`command = "fake-inside-multiline"`,
		`[mcp_servers.fake_after]`,
		`"""`,
		``,
		`[mcp_servers.flowsk]`,
		`# Keep user comments and extra fields intact`,
		`command = "/old/bin/flowsk"`,
		`args = [`,
		`  "mcp",`,
		`  "serve"`,
		`]`,
		`cwd = "/Users/dev/work"`,
		`enabled = true`,
		`startup_timeout_sec = 45`,
		`env = { FLOWSK_WORKSPACE = "eng" }`,
		``,
		`[mcp_servers.other]`,
		`command = "other-mcp"`,
		``,
	}, "\n")
	if err := os.WriteFile(tomlPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	targets, err := skill.ResolveMCPProvidersByIDs(home, []string{"codex"})
	if err != nil || len(targets) != 1 {
		t.Fatalf("ResolveMCPProvidersByIDs(codex): %v", err)
	}

	upd, err := skill.InstallMCPToProvider(targets[0], "/new/bin/flowsk")
	if err != nil || upd.Action != "updated" {
		t.Fatalf("expected updated action on TOML upsert, got %+v err=%v", upd, err)
	}

	unchanged, err := skill.InstallMCPToProvider(targets[0], "/new/bin/flowsk")
	if err != nil || unchanged.Action != "unchanged" {
		t.Fatalf("expected unchanged on second identical TOML upsert, got %+v err=%v", unchanged, err)
	}

	afterBytes, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	after := string(afterBytes)
	for _, want := range []string{
		`command = "fake-inside-multiline"`,
		`# Keep user comments and extra fields intact`,
		`command = "/new/bin/flowsk"`,
		`args = ["mcp", "serve", "--transport", "stdio"]`,
		`cwd = "/Users/dev/work"`,
		`enabled = true`,
		`startup_timeout_sec = 45`,
		`env = { FLOWSK_WORKSPACE = "eng" }`,
		`[mcp_servers.other]`,
	} {
		if !strings.Contains(after, want) {
			t.Fatalf("expected %q preserved in updated TOML, got:\n%s", want, after)
		}
	}
	if strings.Contains(after, `/old/bin/flowsk`) {
		t.Fatalf("expected /old/bin/flowsk to be replaced, got:\n%s", after)
	}
}

func TestMultiHopDanglingSymlinkChainAndAccurateMCPDetection(t *testing.T) {
	home := t.TempDir()

	// 1. 4-hop dangling symlink chain for ~/.cursor/mcp.json -> link1 -> link2 -> link3 -> real/mcp.json
	cursorDir := filepath.Join(home, ".cursor")
	linksDir := filepath.Join(home, "links")
	realTarget := filepath.Join(home, "dotfiles", "cursor-mcp.json")
	if err := os.MkdirAll(cursorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	l1 := filepath.Join(linksDir, "hop1.json")
	l2 := filepath.Join(linksDir, "hop2.json")
	l3 := filepath.Join(linksDir, "hop3.json")
	if err := os.Symlink(realTarget, l3); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(l3, l2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(l2, l1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(l1, filepath.Join(cursorDir, "mcp.json")); err != nil {
		t.Fatal(err)
	}

	cursorTargets, err := skill.ResolveMCPProvidersByIDs(home, []string{"cursor"})
	if err != nil || len(cursorTargets) != 1 {
		t.Fatalf("ResolveMCPProvidersByIDs(cursor): %v", err)
	}
	res, err := skill.InstallMCPToProvider(cursorTargets[0], "/usr/local/bin/flowsk")
	if err != nil || res.Action != "installed" {
		t.Fatalf("InstallMCPToProvider across 4-hop dangling symlink failed: res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(realTarget); statErr != nil {
		t.Fatalf("expected real symlink destination %s to be created: %v", realTarget, statErr)
	}
	if linfo, lErr := os.Lstat(filepath.Join(cursorDir, "mcp.json")); lErr != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected cursor/mcp.json to remain a symlink, err=%v", lErr)
	}

	// 2. ~/.claude.json with project history mentioning "flowsk" MUST NOT report MCPConfigured=true.
	claudeJSONPath := filepath.Join(home, ".claude.json")
	falsePosPayload := `{"projects":{"/Users/dev/github.com/mindmain/flowsk":{"lastPrompt":"run flowsk mcp serve"}},"mcpServers":{"other":{"command":"other"}}}`
	if err := os.WriteFile(claudeJSONPath, []byte(falsePosPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeTargets, err := skill.ResolveProvidersByIDs(home, []string{"claude"})
	if err != nil || len(claudeTargets) != 1 {
		t.Fatal(err)
	}
	if st := skill.InspectProvider(claudeTargets[0]); st.MCPConfigured {
		t.Fatalf("expected MCPConfigured=false when flowsk only appears in projects history, got %+v", st)
	}

	// 3. Large (>4 MiB, <32 MiB) ~/.claude.json WITH mcpServers.flowsk MUST report MCPConfigured=true.
	padding := strings.Repeat("x", 5*1024*1024)
	largePayload := `{"historyPadding":"` + padding + `","mcpServers":{"flowsk":{"command":"flowsk","args":["mcp","serve","--transport","stdio"]}}}`
	if err := os.WriteFile(claudeJSONPath, []byte(largePayload), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := skill.InspectProvider(claudeTargets[0]); !st.MCPConfigured {
		t.Fatalf("expected MCPConfigured=true on 5 MiB ~/.claude.json with mcpServers.flowsk, got %+v", st)
	}

	// 4. TOML with [mcp_servers.flowsk] inside multiline string MUST report MCPConfigured=false.
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeTOML := "notes = '''\n[mcp_servers.flowsk]\ncommand = \"flowsk\"\n'''\n"
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(fakeTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	codexTargets, _ := skill.ResolveProvidersByIDs(home, []string{"codex"})
	if st := skill.InspectProvider(codexTargets[0]); st.MCPConfigured {
		t.Fatalf("expected MCPConfigured=false when [mcp_servers.flowsk] is inside ''' multiline string")
	}
}

func TestAntigravityCanonicalConfigPathsAndLegacySkillCleanup(t *testing.T) {
	home := t.TempDir()

	// Seed legacy ~/.gemini/antigravity/skills/{flowsk,flowsk-review}/SKILL.md and a sibling skill.
	legacyFlowskDir := filepath.Join(home, ".gemini", "antigravity", "skills", "flowsk")
	legacyReviewDir := filepath.Join(home, ".gemini", "antigravity", "skills", "flowsk-review")
	legacySiblingDir := filepath.Join(home, ".gemini", "antigravity", "skills", "other-skill")
	if err := os.MkdirAll(legacyFlowskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(legacyReviewDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(legacySiblingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacySkillPath := filepath.Join(legacyFlowskDir, "SKILL.md")
	legacyReviewPath := filepath.Join(legacyReviewDir, "SKILL.md")
	if err := os.WriteFile(legacySkillPath, []byte("# legacy antigravity skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyReviewPath, []byte("# legacy antigravity review skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacySiblingDir, "SKILL.md"), []byte("# sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	targets, err := skill.ResolveProvidersByIDs(home, []string{"antigravity"})
	if err != nil || len(targets) != 1 {
		t.Fatalf("ResolveProvidersByIDs(antigravity): %v", err)
	}
	ag := targets[0]

	wantPlanPath := filepath.Join(home, ".gemini", "config", "skills", "flowsk-plan", "SKILL.md")
	wantDevPath := filepath.Join(home, ".gemini", "config", "skills", "flowsk-dev", "SKILL.md")
	wantReviewPath := filepath.Join(home, ".gemini", "config", "skills", "flowsk-review", "SKILL.md")
	wantMCPPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	if ag.SkillPlanFilePath != wantPlanPath || ag.SkillDevFilePath != wantDevPath || ag.SkillReviewFilePath != wantReviewPath || ag.MCPConfigPath != wantMCPPath {
		t.Fatalf("expected canonical ~/.gemini/config paths (%s, %s, %s, %s), got (%s, %s, %s, %s)",
			wantPlanPath, wantDevPath, wantReviewPath, wantMCPPath, ag.SkillPlanFilePath, ag.SkillDevFilePath, ag.SkillReviewFilePath, ag.MCPConfigPath)
	}

	// Also seed pre-split ~/.gemini/config/skills/flowsk/SKILL.md to verify migration cleanup!
	sameDirLegacy := filepath.Join(home, ".gemini", "config", "skills", "flowsk", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(sameDirLegacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sameDirLegacy, []byte("# pre-split flowsk skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-split single skill counts as Installed=true, UpToDate=false so install upgrades it cleanly!
	pre := skill.InspectProvider(ag)
	if !pre.Detected || !pre.Installed || pre.UpToDate {
		t.Fatalf("expected Detected=true, Installed=true (legacy), UpToDate=false before upgrade, got %+v", pre)
	}

	// Installing writes flowsk-plan + flowsk-dev + flowsk-review AND removes all legacy SKILL.md files!
	res, err := skill.InstallToProvider(ag)
	if err != nil || res.Action != "updated" {
		t.Fatalf("InstallToProvider(antigravity): res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(wantPlanPath); err != nil {
		t.Fatalf("expected canonical plan skill installed at %s: %v", wantPlanPath, err)
	}
	if _, err := os.Stat(wantDevPath); err != nil {
		t.Fatalf("expected canonical dev skill installed at %s: %v", wantDevPath, err)
	}
	if _, err := os.Stat(wantReviewPath); err != nil {
		t.Fatalf("expected canonical review skill installed at %s: %v", wantReviewPath, err)
	}
	if _, err := os.Stat(legacySkillPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected legacy skill %s to be cleaned up, stat err=%v", legacySkillPath, err)
	}
	if _, err := os.Stat(legacyReviewPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected legacy review skill %s to be cleaned up, stat err=%v", legacyReviewPath, err)
	}
	if _, err := os.Stat(sameDirLegacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pre-split skill %s to be cleaned up, stat err=%v", sameDirLegacy, err)
	}
	if _, err := os.Stat(filepath.Join(legacySiblingDir, "SKILL.md")); err != nil {
		t.Fatalf("expected legacy sibling skill to remain untouched: %v", err)
	}

	post := skill.InspectProvider(ag)
	if !post.Installed || !post.UpToDate {
		t.Fatalf("expected Installed=true and UpToDate=true after install, got %+v", post)
	}

	// If an obsolete flowsk/SKILL.md coexists with an up-to-date catalog, UpToDate must be false
	// and InstalledHash must differ from ExpectedHash until InstallToProvider cleans it up.
	if err := os.MkdirAll(filepath.Dir(sameDirLegacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sameDirLegacy, []byte("# stale legacy coexistence\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	coexist := skill.InspectProvider(ag)
	if !coexist.Installed || coexist.UpToDate || coexist.InstalledHash == coexist.ExpectedHash {
		t.Fatalf("expected UpToDate=false and distinct InstalledHash when legacy flowsk/SKILL.md coexists, got %+v", coexist)
	}
	cleanupRes, err := skill.InstallToProvider(ag)
	if err != nil || cleanupRes.Action != "updated" {
		t.Fatalf("expected updated action cleaning up coexisting legacy skill, res=%+v err=%v", cleanupRes, err)
	}
	if _, err := os.Stat(sameDirLegacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected coexisting legacy skill %s to be removed, stat err=%v", sameDirLegacy, err)
	}
}

func TestAntigravityT3CodeSecondaryMCPSyncAndDriftDetection(t *testing.T) {
	home := t.TempDir()

	// Simulate T3 Code's isolated Antigravity ACP profile folder with a 0-byte mcp_config.json
	// while skills is symlinked to ~/.gemini/config/skills.
	agSkillsDir := filepath.Join(home, ".gemini", "config", "skills")
	t3ConfigDir := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "ac0a3dfd6dddb20962ce", "config")
	if err := os.MkdirAll(agSkillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(t3ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(agSkillsDir, filepath.Join(t3ConfigDir, "skills")); err != nil {
		t.Fatal(err)
	}
	t3MCPPath := filepath.Join(t3ConfigDir, "mcp_config.json")
	if err := os.WriteFile(t3MCPPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed primary ~/.gemini/config/mcp_config.json with flowsk already configured, leaving T3 0-byte.
	primaryMCPPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	primaryInitial := `{"mcpServers":{"flowsk":{"command":"/usr/local/bin/flowsk","args":["mcp","serve","--transport","stdio"]}}}` + "\n"
	if err := os.WriteFile(primaryMCPPath, []byte(primaryInitial), 0o600); err != nil {
		t.Fatal(err)
	}

	targets, err := skill.ResolveMCPProvidersByIDs(home, []string{"antigravity"})
	if err != nil || len(targets) != 1 {
		t.Fatalf("ResolveMCPProvidersByIDs(antigravity): %v", err)
	}
	ag := targets[0]
	if len(ag.SecondaryMCPConfigPaths) != 1 || ag.SecondaryMCPConfigPaths[0] != t3MCPPath {
		t.Fatalf("expected T3 secondary MCP path %q discovered, got %+v", t3MCPPath, ag.SecondaryMCPConfigPaths)
	}

	// Before syncing, InspectProvider must report MCPConfigured=true AND UnsyncedMCPPaths=[t3MCPPath].
	driftStatus := skill.InspectProvider(ag)
	if !driftStatus.MCPConfigured || len(driftStatus.UnsyncedMCPPaths) != 1 || driftStatus.UnsyncedMCPPaths[0] != t3MCPPath {
		t.Fatalf("expected drift detected on T3 profile MCP config, got %+v", driftStatus)
	}

	// InstallMCPToProvider synchronizes the 0-byte T3 mcp_config.json and reports Action="updated".
	instRes, err := skill.InstallMCPToProvider(ag, "/usr/local/bin/flowsk")
	if err != nil {
		t.Fatalf("InstallMCPToProvider(antigravity): %v", err)
	}
	if instRes.Action != "updated" || len(instRes.SyncedSecondaryPaths) != 1 || instRes.SyncedSecondaryPaths[0] != t3MCPPath {
		t.Fatalf("expected Action=updated and SyncedSecondaryPaths=[%s], got %+v", t3MCPPath, instRes)
	}

	syncedStatus := skill.InspectProvider(ag)
	if !syncedStatus.MCPConfigured || len(syncedStatus.UnsyncedMCPPaths) != 0 || len(syncedStatus.SyncedMCPPaths) != 1 {
		t.Fatalf("expected 0 unsynced paths after install, got %+v", syncedStatus)
	}

	// UninstallMCPFromProvider removes flowsk from both primary and T3 profile while keeping T3 mcp_config.json valid JSON on disk.
	unRes, err := skill.UninstallMCPFromProvider(ag)
	if err != nil || unRes.Action != "removed" {
		t.Fatalf("UninstallMCPFromProvider(antigravity): res=%+v err=%v", unRes, err)
	}
	afterUninstall := skill.InspectProvider(ag)
	if afterUninstall.MCPConfigured || len(afterUninstall.SyncedMCPPaths) != 0 {
		t.Fatalf("expected flowsk removed from primary and T3 profile configs, got %+v", afterUninstall)
	}
	rawT3After, err := os.ReadFile(t3MCPPath)
	if err != nil {
		t.Fatalf("expected T3 mcp_config.json file preserved on disk: %v", err)
	}
	var parsedT3 map[string]any
	if err := json.Unmarshal(rawT3After, &parsedT3); err != nil {
		t.Fatalf("expected T3 mcp_config.json to remain valid JSON after uninstall, got %q: %v", string(rawT3After), err)
	}
}
