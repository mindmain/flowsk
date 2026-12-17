// File profiles.go implements the multi-instance YAML profile registry stored in
// `~/.flowsk/config.yaml` (`ProfileStore`, `ProfileConfig`, `DockerProfileMeta`),
// profile slug validation, atomic 0700/0600 YAML persistence, and effective
// profile resolution with full backward compatibility for legacy flat configs.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mindmain/flowsk/internal/domain/errs"
	"go.yaml.in/yaml/v3"
)

var profileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

var knownTopLevelConfigKeys = map[string]bool{
	"workspace":      true,
	"db-path":        true,
	"server-url":     true,
	"auth-token":     true,
	"project":        true,
	"actor":          true,
	"format":         true,
	"max-tokens":     true,
	"active-profile": true,
	"profiles":       true,
}

// ProfileKind identifies the runtime topology for a named Flowsk instance profile.
type ProfileKind string

const (
	// ProfileKindLocal selects direct in-process local SQLite persistence (`~/.flowsk/flowsk.db`).
	ProfileKindLocal ProfileKind = "local"

	// ProfileKindDocker selects a Flowsk instance managed inside a Docker container stack.
	ProfileKindDocker ProfileKind = "docker"

	// ProfileKindRemote selects a shared remote or LAN Flowsk ConnectRPC server endpoint.
	ProfileKindRemote ProfileKind = "remote"
)

// Valid reports whether k is a supported ProfileKind (`local`, `docker`, or `remote`).
func (k ProfileKind) Valid() bool {
	switch k {
	case ProfileKindLocal, ProfileKindDocker, ProfileKindRemote:
		return true
	default:
		return false
	}
}

// DockerProfileMeta stores managed container metadata for a `docker` profile in `~/.flowsk/config.yaml`.
type DockerProfileMeta struct {
	// Image is the container image repository (for example, `ghcr.io/mindmain/flowsk`).
	Image string `yaml:"image,omitempty" json:"image,omitempty"`

	// Tag is the container image tag (for example, `v1.2.0` or `latest`).
	Tag string `yaml:"tag,omitempty" json:"tag,omitempty"`

	// ContainerName is the Docker container name for the Flowsk service.
	ContainerName string `yaml:"container-name,omitempty" json:"container_name,omitempty"`

	// StackPrefix is the Docker Compose project name isolating containers and volumes.
	StackPrefix string `yaml:"stack-prefix,omitempty" json:"stack_prefix,omitempty"`

	// ComposeDir is the client-local directory holding the managed `docker-compose.yml` under `~/.flowsk/docker/`.
	ComposeDir string `yaml:"compose-dir,omitempty" json:"compose_dir,omitempty"`

	// Port is the host loopback TCP port mapped to the container's HTTP listener.
	Port int `yaml:"port,omitempty" json:"port,omitempty"`

	// DBDriver identifies the database driver used inside the container (`sqlite` or `postgres`).
	DBDriver string `yaml:"db-driver,omitempty" json:"db_driver,omitempty"`
}

// ProfileConfig captures the connection, defaults, and optional Docker metadata
// for one named Flowsk instance profile.
type ProfileConfig struct {
	// Kind selects `local`, `docker`, or `remote` execution topology.
	Kind ProfileKind `yaml:"kind,omitempty" json:"kind,omitempty"`

	// InstanceID caches the permanent immutable Flowsk instance UUID reported by the instance.
	InstanceID string `yaml:"instance-id,omitempty" json:"instance_id,omitempty"`

	// DBPath overrides the local SQLite database file path for `local` profiles.
	DBPath string `yaml:"db-path,omitempty" json:"db_path,omitempty"`

	// ServerURL sets the ConnectRPC HTTP/HTTPS base endpoint for `docker` or `remote` profiles.
	ServerURL string `yaml:"server-url,omitempty" json:"server_url,omitempty"`

	// AuthToken stores an optional bearer credential for authenticated remote/Docker instances.
	AuthToken string `yaml:"auth-token,omitempty" json:"auth_token,omitempty"`

	// Workspace sets the default multi-tenant workspace slug or UUID for this profile.
	Workspace string `yaml:"workspace,omitempty" json:"workspace,omitempty"`

	// Project sets an optional default logical project key or UUID for this profile.
	Project string `yaml:"project,omitempty" json:"project,omitempty"`

	// Actor sets the default human or AI agent actor handle for this profile.
	Actor string `yaml:"actor,omitempty" json:"actor,omitempty"`

	// Format sets the default CLI output encoding (`auto`, `human`, `compact`, `tsv`, `jsonl`, `json`, `md`).
	Format string `yaml:"format,omitempty" json:"format,omitempty"`

	// MaxTokens sets an optional default output token budget (0 = unlimited).
	MaxTokens int `yaml:"max-tokens,omitempty" json:"max_tokens,omitempty"`

	// Docker carries optional managed container metadata when Kind is `docker`.
	Docker *DockerProfileMeta `yaml:"docker,omitempty" json:"docker,omitempty"`
}

// Redacted returns a copy of ProfileConfig with AuthToken masked for safe diagnostics.
func (p ProfileConfig) Redacted() ProfileConfig {
	out := p
	if strings.TrimSpace(out.AuthToken) != "" {
		out.AuthToken = RedactedMask
	}
	return out
}

// String renders a diagnostic summary of ProfileConfig with AuthToken masked.
func (p ProfileConfig) String() string {
	r := p.Redacted()
	return fmt.Sprintf(
		"ProfileConfig{Kind:%q, InstanceID:%q, DBPath:%q, ServerURL:%q, AuthToken:%q, Workspace:%q, Project:%q, Actor:%q, Format:%q, MaxTokens:%d}",
		r.Kind,
		r.InstanceID,
		r.DBPath,
		r.ServerURL,
		r.AuthToken,
		r.Workspace,
		r.Project,
		r.Actor,
		r.Format,
		r.MaxTokens,
	)
}

// ProfileStore models the full `~/.flowsk/config.yaml` schema, combining backward-compatible
// top-level legacy keys with multi-instance `active-profile`, named `profiles`, and
// preserved unknown YAML keys (`Extra`).
type ProfileStore struct {
	// Workspace is the legacy top-level default workspace slug.
	Workspace string `yaml:"workspace,omitempty"`

	// DBPath is the legacy top-level local SQLite database file path.
	DBPath string `yaml:"db-path,omitempty"`

	// ServerURL is the legacy top-level remote ConnectRPC server URL.
	ServerURL string `yaml:"server-url,omitempty"`

	// AuthToken is the legacy top-level bearer authentication credential.
	AuthToken string `yaml:"auth-token,omitempty"`

	// Project is the legacy top-level default logical project key or UUID.
	Project string `yaml:"project,omitempty"`

	// Actor is the legacy top-level default human or agent actor handle.
	Actor string `yaml:"actor,omitempty"`

	// Format is the legacy top-level default CLI output encoding.
	Format string `yaml:"format,omitempty"`

	// MaxTokens is the legacy top-level default output token ceiling (0 = unlimited).
	MaxTokens int `yaml:"max-tokens,omitempty"`

	// ActiveProfile identifies the active named profile key inside Profiles (empty uses legacy/local defaults).
	ActiveProfile string `yaml:"active-profile,omitempty"`

	// Profiles maps validated profile slugs to their ProfileConfig definitions.
	Profiles map[string]ProfileConfig `yaml:"profiles,omitempty"`

	// Extra preserves unrecognized top-level YAML keys across load/save cycles.
	Extra map[string]any `yaml:",inline"`
}

// ValidateProfileName validates that name matches the profile slug contract
// (`^[a-z0-9][a-z0-9_-]{0,63}$`).
func ValidateProfileName(name string) error {
	if !profileNamePattern.MatchString(name) {
		return errs.Validation(
			"config.ValidateProfileName",
			fmt.Sprintf("invalid profile name %q: must match ^[a-z0-9][a-z0-9_-]{0,63}$", name),
			errs.FieldViolation{
				Field:       "profile",
				Description: "profile name must be 1-64 lowercase ASCII letters, digits, hyphens, or underscores starting with a letter or digit",
			},
		)
	}
	return nil
}

// ValidateServerURL validates and normalizes an optional HTTP/HTTPS ConnectRPC server URL.
// Empty inputs return ("", nil).
func ValidateServerURL(raw string) (string, error) {
	normalized, violation := normalizeOptionalServerURL(raw)
	if violation != nil {
		return "", errs.Validation("config.ValidateServerURL", violation.Description, *violation)
	}
	return normalized, nil
}

// LoadProfileStore reads and parses `~/.flowsk/config.yaml` from path.
// When path does not exist, it returns an empty initialized ProfileStore with a non-nil Profiles map.
func LoadProfileStore(path string) (ProfileStore, error) {
	const op = "config.LoadProfileStore"
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ProfileStore{}, errs.Validation(op, "config file path must not be empty", errs.FieldViolation{
			Field:       "path",
			Description: "config file path must not be empty",
		})
	}
	cleanPath := filepath.Clean(trimmed)

	data, err := os.ReadFile(cleanPath) // #nosec G304 -- user-scoped config path resolved via ~/.flowsk/config.yaml or --config
	if err != nil {
		if os.IsNotExist(err) {
			return ProfileStore{
				Profiles: map[string]ProfileConfig{},
				Extra:    map[string]any{},
			}, nil
		}
		return ProfileStore{}, fmt.Errorf("%s: read %q: %w", op, cleanPath, err)
	}

	if strings.TrimSpace(string(data)) == "" {
		return ProfileStore{
			Profiles: map[string]ProfileConfig{},
			Extra:    map[string]any{},
		}, nil
	}

	var store ProfileStore
	if err := yaml.Unmarshal(data, &store); err != nil {
		return ProfileStore{}, errs.Wrap(errs.ErrValidation, op, fmt.Sprintf("parse YAML config %q", cleanPath), err)
	}
	if store.Profiles == nil {
		store.Profiles = map[string]ProfileConfig{}
	}
	if store.Extra == nil {
		store.Extra = map[string]any{}
	}
	return store, nil
}

// SaveProfileStore atomically writes store as YAML to path, ensuring the parent
// directory has 0700 permissions and the resulting config file has 0600 permissions.
func SaveProfileStore(path string, store ProfileStore) error {
	const op = "config.SaveProfileStore"
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errs.Validation(op, "config file path must not be empty", errs.FieldViolation{
			Field:       "path",
			Description: "config file path must not be empty",
		})
	}
	cleanPath := filepath.Clean(trimmed)

	toSave := store
	if len(toSave.Profiles) == 0 {
		toSave.Profiles = nil
	}
	if len(toSave.Extra) > 0 {
		filtered := make(map[string]any, len(toSave.Extra))
		for k, v := range toSave.Extra {
			if !knownTopLevelConfigKeys[strings.ToLower(strings.TrimSpace(k))] {
				filtered[k] = v
			}
		}
		toSave.Extra = filtered
	} else {
		toSave.Extra = nil
	}

	var doc yaml.Node
	if err := doc.Encode(toSave); err != nil {
		return fmt.Errorf("%s: encode profile store: %w", op, err)
	}
	quoteYAMLStringValues(&doc, false)

	var yamlBuf bytes.Buffer
	enc := yaml.NewEncoder(&yamlBuf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return fmt.Errorf("%s: marshal YAML: %w", op, err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("%s: finalize YAML encoder: %w", op, err)
	}

	var out bytes.Buffer
	out.WriteString("# Flowsk user-level client configuration (never stored inside Git repositories)\n")
	out.Write(yamlBuf.Bytes())

	return writeAtomicSecureYAML(cleanPath, out.Bytes())
}

// ResolveEffectiveProfile selects the active ProfileConfig from store according to
// requestedProfile (explicit --profile / FLOWSK_PROFILE) or store.ActiveProfile,
// falling back to top-level legacy keys when no profile is active.
func ResolveEffectiveProfile(store ProfileStore, requestedProfile string) (string, ProfileConfig, bool, error) {
	const op = "config.ResolveEffectiveProfile"

	req := strings.TrimSpace(requestedProfile)
	if req != "" {
		prof, ok := store.Profiles[req]
		if !ok {
			return "", ProfileConfig{}, false, errs.Validation(
				op,
				fmt.Sprintf("profile %q not found in config.yaml", req),
				errs.FieldViolation{
					Field:       "profile",
					Description: fmt.Sprintf("profile %q does not exist", req),
				},
			)
		}
		norm, err := normalizeEffectiveProfile(op, req, prof)
		if err != nil {
			return "", ProfileConfig{}, false, err
		}
		return req, norm, true, nil
	}

	active := strings.TrimSpace(store.ActiveProfile)
	if active != "" {
		prof, ok := store.Profiles[active]
		if !ok {
			return "", ProfileConfig{}, false, errs.Validation(
				op,
				fmt.Sprintf("active-profile %q not found in config.yaml", active),
				errs.FieldViolation{
					Field:       "active-profile",
					Description: fmt.Sprintf("active-profile %q does not exist", active),
				},
			)
		}
		norm, err := normalizeEffectiveProfile(op, active, prof)
		if err != nil {
			return "", ProfileConfig{}, false, err
		}
		return active, norm, true, nil
	}

	legacyKind := ProfileKindLocal
	if strings.TrimSpace(store.ServerURL) != "" {
		legacyKind = ProfileKindRemote
	}
	return "", ProfileConfig{
		Kind:      legacyKind,
		DBPath:    store.DBPath,
		ServerURL: store.ServerURL,
		AuthToken: store.AuthToken,
		Workspace: store.Workspace,
		Project:   store.Project,
		Actor:     store.Actor,
		Format:    store.Format,
		MaxTokens: store.MaxTokens,
	}, false, nil
}

func normalizeEffectiveProfile(op, name string, prof ProfileConfig) (ProfileConfig, error) {
	out := prof
	if out.Kind != "" && !out.Kind.Valid() {
		return ProfileConfig{}, errs.Validation(
			op,
			fmt.Sprintf("profile %q has invalid kind %q (must be local, docker, or remote)", name, out.Kind),
			errs.FieldViolation{
				Field:       "kind",
				Description: fmt.Sprintf("unsupported profile kind %q", out.Kind),
			},
		)
	}
	if out.Kind == "" {
		switch {
		case out.Docker != nil:
			out.Kind = ProfileKindDocker
		case strings.TrimSpace(out.ServerURL) != "":
			out.Kind = ProfileKindRemote
		default:
			out.Kind = ProfileKindLocal
		}
	}
	return out, nil
}

func quoteYAMLStringValues(node *yaml.Node, isMapKey bool) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			quoteYAMLStringValues(child, false)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			quoteYAMLStringValues(node.Content[i], true)
			quoteYAMLStringValues(node.Content[i+1], false)
		}
	case yaml.SequenceNode:
		for _, elem := range node.Content {
			quoteYAMLStringValues(elem, false)
		}
	case yaml.ScalarNode:
		if !isMapKey && node.Tag == "!!str" {
			node.Style = yaml.DoubleQuotedStyle
		}
	}
}

func writeAtomicSecureYAML(cleanPath string, content []byte) error {
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %q: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod config directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".flowsk-config-*")
	if err != nil {
		return fmt.Errorf("create temp config file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmpName, cleanPath); err != nil {
		return fmt.Errorf("rename temp config file to %q: %w", cleanPath, err)
	}
	cleanup = false
	if err := os.Chmod(cleanPath, 0o600); err != nil {
		return fmt.Errorf("chmod config file %q: %w", cleanPath, err)
	}
	return nil
}
