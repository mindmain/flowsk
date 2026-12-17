// Package config_test verifies multi-profile YAML configuration persistence,
// legacy flat config backward compatibility, slug validation, effective profile
// resolution, 0700/0600 file permissions, and secret redaction.
package config_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

// TestValidateProfileName verifies valid and invalid profile slug patterns.
func TestValidateProfileName(t *testing.T) {
	t.Parallel()

	valid := []string{"local", "a", "docker-1", "office_prod", "n1", strings.Repeat("a", 64)}
	for _, name := range valid {
		if err := config.ValidateProfileName(name); err != nil {
			t.Fatalf("expected valid profile name %q, got err: %v", name, err)
		}
	}

	invalid := []string{"", " ", "Office", "my.profile", "-leading", "_leading", "has space", "a/b", strings.Repeat("a", 65)}
	for _, name := range invalid {
		err := config.ValidateProfileName(name)
		if err == nil || !errors.Is(err, errs.ErrValidation) {
			t.Fatalf("expected ErrValidation for invalid profile name %q, got %v", name, err)
		}
	}
}

// TestProfileStore_LoadMissingAndLegacyFlatYAML verifies missing-file handling
// and 100% backward compatibility with legacy single-profile flat YAML configs.
func TestProfileStore_LoadMissingAndLegacyFlatYAML(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	missingPath := filepath.Join(tmp, "nonexistent", "config.yaml")

	emptyStore, err := config.LoadProfileStore(missingPath)
	if err != nil {
		t.Fatalf("LoadProfileStore on missing file failed: %v", err)
	}
	if emptyStore.Profiles == nil {
		t.Fatal("expected initialized non-nil Profiles map for missing config")
	}

	legacyLocalPath := filepath.Join(tmp, "legacy-local.yaml")
	legacyLocalYAML := `
workspace: "acme"
db-path: "/var/tmp/flowsk.db"
actor: "mario"
format: "compact"
max-tokens: 400
custom-flag: true
`
	if err := os.WriteFile(legacyLocalPath, []byte(legacyLocalYAML), 0o600); err != nil {
		t.Fatalf("write legacy-local.yaml: %v", err)
	}
	store, err := config.LoadProfileStore(legacyLocalPath)
	if err != nil {
		t.Fatalf("LoadProfileStore legacy local failed: %v", err)
	}
	name, prof, fromProfile, err := config.ResolveEffectiveProfile(store, "")
	if err != nil {
		t.Fatalf("ResolveEffectiveProfile legacy local failed: %v", err)
	}
	if fromProfile || name != "" {
		t.Fatalf("expected legacy fallback (fromProfile=false, name=\"\"), got fromProfile=%t name=%q", fromProfile, name)
	}
	if prof.Kind != config.ProfileKindLocal || prof.Workspace != "acme" || prof.DBPath != "/var/tmp/flowsk.db" || prof.MaxTokens != 400 {
		t.Fatalf("unexpected legacy local resolved profile: %+v", prof)
	}

	legacyRemotePath := filepath.Join(tmp, "legacy-remote.yaml")
	legacyRemoteYAML := `
workspace: "prod"
server-url: "https://flowsk.example.com"
auth-token: "tok_legacy_123"
`
	if err := os.WriteFile(legacyRemotePath, []byte(legacyRemoteYAML), 0o600); err != nil {
		t.Fatalf("write legacy-remote.yaml: %v", err)
	}
	remoteStore, err := config.LoadProfileStore(legacyRemotePath)
	if err != nil {
		t.Fatalf("LoadProfileStore legacy remote failed: %v", err)
	}
	_, remoteProf, fromProfile, err := config.ResolveEffectiveProfile(remoteStore, "")
	if err != nil {
		t.Fatalf("ResolveEffectiveProfile legacy remote failed: %v", err)
	}
	if fromProfile || remoteProf.Kind != config.ProfileKindRemote || remoteProf.ServerURL != "https://flowsk.example.com" {
		t.Fatalf("unexpected legacy remote resolved profile: fromProfile=%t prof=%+v", fromProfile, remoteProf)
	}
}

// TestProfileStore_RoundTripPermissionsAndExtraPreservation verifies atomic
// 0700/0600 saving, multi-profile round-tripping, DockerProfileMeta, and
// unknown top-level key preservation.
func TestProfileStore_RoundTripPermissionsAndExtraPreservation(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "flowsk-home")
	cfgPath := filepath.Join(cfgDir, "config.yaml")

	original := config.ProfileStore{
		Workspace:     "default",
		DBPath:        "/home/user/.flowsk/flowsk.db",
		Actor:         "alice",
		Format:        "auto",
		ActiveProfile: "docker-dev",
		Profiles: map[string]config.ProfileConfig{
			"local-work": {
				Kind:      config.ProfileKindLocal,
				DBPath:    "/home/user/.flowsk/work.db",
				Workspace: "work",
				Project:   "CORE",
			},
			"docker-dev": {
				Kind:       config.ProfileKindDocker,
				InstanceID: "019c8e12-4a20-7000-8000-000000000001",
				ServerURL:  "http://127.0.0.1:18080",
				AuthToken:  "tok_docker_secret",
				Workspace:  "eng",
				Format:     "compact",
				MaxTokens:  1500,
				Docker: &config.DockerProfileMeta{
					Image:         "ghcr.io/mindmain/flowsk",
					Tag:           "v1.2.0",
					ContainerName: "flowsk-docker-dev",
					StackPrefix:   "flowsk-docker-dev",
					ComposeDir:    "/home/user/.flowsk/docker/docker-dev",
					Port:          18080,
					DBDriver:      "sqlite",
				},
			},
			"office": {
				Kind:      config.ProfileKindRemote,
				ServerURL: "https://flowsk.office.internal",
				AuthToken: "tok_office_secret",
				Workspace: "office",
			},
		},
		Extra: map[string]any{
			"custom-feature": "enabled",
			"custom-nested": map[string]any{
				"retries": 3,
				"tags":    []any{"alpha", "beta"},
			},
		},
	}

	if err := config.SaveProfileStore(cfgPath, original); err != nil {
		t.Fatalf("SaveProfileStore failed: %v", err)
	}

	dirInfo, err := os.Stat(cfgDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 dir mode, err=%v mode=%v", err, dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(cfgPath)
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 file mode, err=%v mode=%v", err, fileInfo.Mode().Perm())
	}

	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read saved config.yaml: %v", err)
	}
	raw := string(rawBytes)
	if !strings.Contains(raw, `active-profile: "docker-dev"`) || !strings.Contains(raw, `custom-feature: "enabled"`) {
		t.Fatalf("unexpected serialized YAML:\n%s", raw)
	}

	reloaded, err := config.LoadProfileStore(cfgPath)
	if err != nil {
		t.Fatalf("LoadProfileStore after save failed: %v", err)
	}
	if reloaded.ActiveProfile != "docker-dev" || len(reloaded.Profiles) != 3 {
		t.Fatalf("unexpected reloaded store: %+v", reloaded)
	}
	if reloaded.Extra["custom-feature"] != "enabled" {
		t.Fatalf("expected custom-feature preserved, got %#v", reloaded.Extra)
	}
	dockerProf := reloaded.Profiles["docker-dev"]
	if dockerProf.Docker == nil || dockerProf.Docker.Port != 18080 || dockerProf.Docker.DBDriver != "sqlite" || dockerProf.Docker.Image != "ghcr.io/mindmain/flowsk" {
		t.Fatalf("expected DockerProfileMeta round-trip, got %+v", dockerProf.Docker)
	}
	if dockerProf.InstanceID != "019c8e12-4a20-7000-8000-000000000001" || dockerProf.MaxTokens != 1500 {
		t.Fatalf("unexpected reloaded docker profile fields: %+v", dockerProf)
	}
}

// TestResolveEffectiveProfile_ErrorsAndRedaction verifies explicit/active profile
// lookup errors, invalid kind detection, and ProfileConfig token redaction.
func TestResolveEffectiveProfile_ErrorsAndRedaction(t *testing.T) {
	t.Parallel()

	store := config.ProfileStore{
		ActiveProfile: "office",
		Profiles: map[string]config.ProfileConfig{
			"office": {
				Kind:      config.ProfileKindRemote,
				ServerURL: "https://flowsk.example.com",
				AuthToken: "ultra-secret-bearer-token",
			},
			"badkind": {
				Kind: config.ProfileKind("kubernetes"),
			},
			"inferred": {
				ServerURL: "https://inferred.example.com",
			},
		},
	}

	// 1. Active profile resolves cleanly.
	name, prof, fromProfile, err := config.ResolveEffectiveProfile(store, "")
	if err != nil || !fromProfile || name != "office" {
		t.Fatalf("expected active profile office, got name=%q from=%t err=%v", name, fromProfile, err)
	}
	redacted := prof.Redacted()
	if redacted.AuthToken != config.RedactedMask || strings.Contains(fmt.Sprint(prof), "ultra-secret-bearer-token") {
		t.Fatalf("expected ProfileConfig secret redaction, got redacted=%q string=%q", redacted.AuthToken, fmt.Sprint(prof))
	}

	// 2. Requested profile overrides ActiveProfile and infers kind when empty.
	name, prof, fromProfile, err = config.ResolveEffectiveProfile(store, "inferred")
	if err != nil || !fromProfile || name != "inferred" || prof.Kind != config.ProfileKindRemote {
		t.Fatalf("expected inferred remote profile, got name=%q from=%t prof=%+v err=%v", name, fromProfile, prof, err)
	}

	// 3. Unknown requested profile returns ErrValidation.
	if _, _, _, err := config.ResolveEffectiveProfile(store, "does-not-exist"); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for missing requested profile, got %v", err)
	}

	// 4. Unknown active-profile returns ErrValidation.
	broken := store
	broken.ActiveProfile = "ghost"
	if _, _, _, err := config.ResolveEffectiveProfile(broken, ""); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for missing active-profile, got %v", err)
	}

	// 5. Invalid kind returns ErrValidation.
	if _, _, _, err := config.ResolveEffectiveProfile(store, "badkind"); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid profile kind, got %v", err)
	}

	// 6. ValidateServerURL accepts http/https and rejects ftp/empty host.
	if norm, err := config.ValidateServerURL("https://flowsk.example.com/"); err != nil || norm != "https://flowsk.example.com" {
		t.Fatalf("expected normalized https URL, got %q err=%v", norm, err)
	}
	if _, err := config.ValidateServerURL("ftp://flowsk.example.com"); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for ftp:// URL, got %v", err)
	}
}
