// File db.go implements the `flowsk db` CLI subcommand group (`migrate`, `ping`,
// `snapshot`) for reversible Goose SQL migrations, connectivity checks, and
// atomic SQLite volume snapshots (`create`, `list`, `verify`, `restore`, `prune`).
package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

type dbCommandDeps interface {
	DatabaseDependency
	FormatterDependency
}

type dbHandler struct {
	v         *viper.Viper
	dbCmd     *cobra.Command
	opts      *GlobalOptions
	admin     DatabaseAdmin
	snapAdmin SnapshotAdmin
	formatter OutputFormatter
}

// newDBCommand constructs `flowsk db` (`migrate up`, `migrate down`,
// `migrate status`, `ping`, `snapshot ...`) for reversible Goose schema
// migrations, health verification, and SQLite volume snapshot management.
func newDBCommand(v *viper.Viper, opts *GlobalOptions, deps dbCommandDeps) *cobra.Command {
	var (
		admin     DatabaseAdmin
		snapAdmin SnapshotAdmin
		formatter OutputFormatter
	)
	if deps != nil {
		admin = deps.DatabaseAdmin()
		formatter = deps.OutputFormatter()
		if sDep, ok := deps.(SnapshotDependency); ok {
			snapAdmin = sDep.SnapshotAdmin()
		}
	}
	dbCmd := &cobra.Command{
		Use:                        "db",
		Short:                      "Run reversible Goose database migrations and health checks (SQLite / PostgreSQL)",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Administers Flowsk persistence backends supporting seamless switching between
local/shared-volume pure-Go SQLite and shared office PostgreSQL.`,
	}

	h := &dbHandler{
		v:         v,
		dbCmd:     dbCmd,
		opts:      opts,
		admin:     admin,
		snapAdmin: snapAdmin,
		formatter: formatter,
	}

	defaultDSN, err := DefaultLocalDBFile()
	if err != nil || strings.TrimSpace(defaultDSN) == "" {
		defaultDSN = "/data/flowsk/flowsk.db"
	}
	dbCmd.PersistentFlags().String("db-driver", "sqlite", "Database engine: sqlite|postgres (env FLOWSK_DB_DRIVER)")
	dbCmd.PersistentFlags().String("db-dsn", defaultDSN, "SQLite file path or PostgreSQL URI (env FLOWSK_DB_DSN)")

	dbCmd.AddCommand(
		h.newMigrateSubcommand(),
		h.newPingSubcommand(),
		h.newSnapshotSubcommand(),
	)

	return dbCmd
}

func (h *dbHandler) resolveDriverAndDSN(cmd *cobra.Command) (string, string, error) {
	return resolveDBDriverAndDSNConfig(cmd, h.v, h.opts, false)
}

func (h *dbHandler) newMigrateSubcommand() *cobra.Command {
	migrateCmd := &cobra.Command{
		Use:                        "migrate",
		Short:                      "Apply, roll back, or inspect Goose SQL migrations",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
	}

	var targetVersion int64
	upCmd := &cobra.Command{
		Use:   "up",
		Short: "Apply pending forward Goose schema migrations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db migrate up context canceled: %w", err)
			}
			if targetVersion < 0 {
				return fmt.Errorf("--target-version must be >= 0, got %d", targetVersion)
			}
			driver, dsn, err := h.resolveDriverAndDSN(cmd)
			if err != nil {
				return err
			}
			if h.admin == nil {
				return ErrNotImplemented
			}
			res, err := h.admin.MigrateUp(ctx, MigrateUpInput{
				Driver:        driver,
				DSN:           dsn,
				TargetVersion: targetVersion,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}
	upCmd.Flags().Int64Var(&targetVersion, "target-version", 0, "Optional target migration version timestamp (0 = latest)")

	var steps int
	downCmd := &cobra.Command{
		Use:   "down",
		Short: "Roll back applied Goose schema migrations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db migrate down context canceled: %w", err)
			}
			if steps <= 0 {
				return fmt.Errorf("--steps must be >= 1, got %d", steps)
			}
			driver, dsn, err := h.resolveDriverAndDSN(cmd)
			if err != nil {
				return err
			}
			if h.admin == nil {
				return ErrNotImplemented
			}
			res, err := h.admin.MigrateDown(ctx, MigrateDownInput{
				Driver: driver,
				DSN:    dsn,
				Steps:  steps,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}
	downCmd.Flags().IntVar(&steps, "steps", 1, "Number of migrations to roll back")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Display applied and pending Goose migration versions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db migrate status context canceled: %w", err)
			}
			driver, dsn, err := h.resolveDriverAndDSN(cmd)
			if err != nil {
				return err
			}
			if h.admin == nil {
				return ErrNotImplemented
			}
			entries, err := h.admin.MigrateStatus(ctx, driver, dsn)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, entries)
		},
	}

	migrateCmd.AddCommand(upCmd, downCmd, statusCmd)
	return migrateCmd
}

func (h *dbHandler) newPingSubcommand() *cobra.Command {
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:   "ping",
		Short: "Verify SQLite WAL or PostgreSQL database connectivity and schema readiness",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db ping context canceled: %w", err)
			}
			if timeout <= 0 {
				return fmt.Errorf("--timeout must be > 0, got %s", timeout)
			}
			driver, dsn, err := h.resolveDriverAndDSN(cmd)
			if err != nil {
				return err
			}
			if h.admin == nil {
				return ErrNotImplemented
			}
			pingCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			start := time.Now()
			if err := h.admin.PingDB(pingCtx, driver, dsn); err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, DBPingView{
				Status:    "ok",
				Driver:    driver,
				LatencyMS: time.Since(start).Milliseconds(),
			})
		},
	}

	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "Maximum connectivity probe timeout")
	return cmd
}

func (h *dbHandler) resolveSQLiteSnapshotTarget(cmd *cobra.Command) (driver, dsn, volDir string, err error) {
	driver, dsn, err = h.resolveDriverAndDSN(cmd)
	if err != nil {
		return "", "", "", err
	}
	if driver != "sqlite" {
		return "", "", "", fmt.Errorf("snapshots require --db-driver sqlite (got %q)", driver)
	}
	volDir = strings.TrimSpace(resolveViperString(cmd, h.v, "volume-dir"))
	if volDir == "" {
		return "", "", "", errors.New("--volume-dir must not be empty")
	}
	if h.snapAdmin == nil {
		return "", "", "", ErrNotImplemented
	}
	return driver, dsn, volDir, nil
}

func (h *dbHandler) newSnapshotSubcommand() *cobra.Command {
	snapshotCmd := &cobra.Command{
		Use:                        "snapshot",
		Aliases:                    []string{"snapshots", "backup"},
		Short:                      "Create, list, verify, restore, and prune SQLite volume snapshots",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Manages consistent point-in-time SQLite backup snapshots (VACUUM INTO + SHA-256
verification + advisory file locking + atomic restore with pre-restore backup).`,
	}

	defaultVol, err := DefaultDataDir()
	if err != nil || strings.TrimSpace(defaultVol) == "" {
		defaultVol = "/data/flowsk"
	}
	snapshotCmd.PersistentFlags().String("volume-dir", defaultVol, "Shared volume directory for advisory locks and SQLite snapshots (env FLOWSK_VOLUME_DIR)")

	var label string
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a consistent online SQLite backup snapshot",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db snapshot create context canceled: %w", err)
			}
			driver, dsn, volDir, err := h.resolveSQLiteSnapshotTarget(cmd)
			if err != nil {
				return err
			}
			res, err := h.snapAdmin.CreateSnapshot(ctx, CreateSnapshotInput{
				Driver:    driver,
				DSN:       dsn,
				VolumeDir: volDir,
				Label:     label,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}
	createCmd.Flags().StringVar(&label, "label", "manual", "Descriptive snapshot label included in the snapshot ID")

	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List finalized SQLite snapshots ordered newest-first",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db snapshot list context canceled: %w", err)
			}
			driver, dsn, volDir, err := h.resolveSQLiteSnapshotTarget(cmd)
			if err != nil {
				return err
			}
			res, err := h.snapAdmin.ListSnapshots(ctx, ListSnapshotsInput{
				Driver:    driver,
				DSN:       dsn,
				VolumeDir: volDir,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	verifyCmd := &cobra.Command{
		Use:   "verify <snapshot-id>",
		Short: "Verify a snapshot's SHA-256 checksum and SQLite integrity",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db snapshot verify context canceled: %w", err)
			}
			driver, dsn, volDir, err := h.resolveSQLiteSnapshotTarget(cmd)
			if err != nil {
				return err
			}
			res, err := h.snapAdmin.VerifySnapshot(ctx, VerifySnapshotInput{
				Driver:     driver,
				DSN:        dsn,
				VolumeDir:  volDir,
				SnapshotID: args[0],
			})
			if err != nil {
				return err
			}
			if renderErr := renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res); renderErr != nil {
				return renderErr
			}
			if !res.Valid {
				return fmt.Errorf("snapshot %q failed verification (checksum_match=%t, integrity_ok=%t)", res.ID, res.ChecksumMatch, res.IntegrityOK)
			}
			return nil
		},
	}

	restoreCmd := &cobra.Command{
		Use:   "restore <snapshot-id>",
		Short: "Verify a snapshot and restore it atomically over the SQLite database",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db snapshot restore context canceled: %w", err)
			}
			driver, dsn, volDir, err := h.resolveSQLiteSnapshotTarget(cmd)
			if err != nil {
				return err
			}
			res, err := h.snapAdmin.RestoreSnapshot(ctx, RestoreSnapshotInput{
				Driver:     driver,
				DSN:        dsn,
				VolumeDir:  volDir,
				SnapshotID: args[0],
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	var keep int
	pruneCmd := &cobra.Command{
		Use:   "prune",
		Short: "Delete older snapshots exceeding --keep retention threshold",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("db snapshot prune context canceled: %w", err)
			}
			if keep < 0 {
				return fmt.Errorf("--keep must be >= 0, got %d", keep)
			}
			driver, dsn, volDir, err := h.resolveSQLiteSnapshotTarget(cmd)
			if err != nil {
				return err
			}
			res, err := h.snapAdmin.PruneSnapshots(ctx, PruneSnapshotsInput{
				Driver:     driver,
				DSN:        dsn,
				VolumeDir:  volDir,
				KeepLatest: keep,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}
	pruneCmd.Flags().IntVar(&keep, "keep", 10, "Number of newest snapshots to keep (>= 0)")

	snapshotCmd.AddCommand(createCmd, listCmd, verifyCmd, restoreCmd, pruneCmd)
	return snapshotCmd
}
