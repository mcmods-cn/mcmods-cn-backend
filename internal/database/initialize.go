package database

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schemaGeneration = 185

const applicationSearchPath = "public, pg_temp"

const schemaMetadataDDL = `create table schema_metadata (
	singleton boolean primary key default true check(singleton),
	generation integer not null check(generation>0),
	definition_fingerprint text not null check(definition_fingerprint ~ '^[a-f0-9]{64}$'),
	catalog_fingerprint text not null check(catalog_fingerprint ~ '^[a-f0-9]{64}$'),
	admin_bootstrapped boolean not null,
	installed_at timestamptz not null default now()
)`

type schemaAction uint8

const (
	checkOnly schemaAction = iota
	installIfEmpty
	installOrUpgrade
	bootstrapInitialAdmin
	bootstrapInstalled
)

// PrepareSchema is the runtime entry point. Only an explicit operator command
// may upgrade an existing installation or bootstrap the administrator.
func PrepareSchema(ctx context.Context, db *pgxpool.Pool, mode string) error {
	switch mode {
	case "", "auto":
		return Initialize(ctx, db)
	case "verify":
		return VerifySchema(ctx, db)
	default:
		return errors.New("DB_SCHEMA_MODE must be auto or verify")
	}
}

type schemaDatabase interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// VerifySchema checks the metadata and the live public catalog under a shared
// migration lock. Even an empty database is opened read-only. A health sampler
// may pass its acquired connection to verify the exact server it probed.
func VerifySchema(ctx context.Context, db schemaDatabase) error {
	return initialize(ctx, db, checkOnly)
}

// Initialize installs the current schema and its first-boot seed data together.
// An existing installation is checked without rewriting its settings or grants.
func Initialize(ctx context.Context, db *pgxpool.Pool) error {
	return initialize(ctx, db, installIfEmpty)
}

// InitializeOrUpgrade is the operator entry point. Application startup only
// validates an existing installation; a new binary cannot migrate a live fleet
// simply by starting against the old database.
func InitializeOrUpgrade(ctx context.Context, db *pgxpool.Pool) error {
	return operatorInstall(ctx, db, installOrUpgrade)
}

// BootstrapAdmin is an explicit operator action available only until this
// installation's initial administrator has been created once.
func BootstrapAdmin(ctx context.Context, db *pgxpool.Pool) error {
	return operatorInstall(ctx, db, bootstrapInitialAdmin)
}

func BootstrapInstalledAdmin(ctx context.Context, db *pgxpool.Pool) error {
	return initialize(ctx, db, bootstrapInstalled)
}

func initialize(ctx context.Context, db schemaDatabase, action schemaAction) (operationErr error) {
	// Each waiting installer must see the preceding commit after the lock is
	// acquired, even if the database has a stricter default isolation level.
	options := pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	lockSQL := `select pg_advisory_xact_lock(hashtext('mcmods-cn-schema-migrations'))`
	if action == checkOnly {
		options.AccessMode = pgx.ReadOnly
		lockSQL = `select pg_advisory_xact_lock_shared(hashtext('mcmods-cn-schema-migrations'))`
	}
	tx, err := db.BeginTx(ctx, options)
	if err != nil {
		return fmt.Errorf("begin database initialization: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			operationErr = errors.Join(operationErr, fmt.Errorf("roll back schema transaction: %w", rollbackErr))
		}
	}()
	// PostgreSQL deparses interval constants and identifiers using session
	// display settings. Use one representation for installation and checks.
	if _, err = tx.Exec(ctx, `select set_config('search_path',$1,true),
		set_config('IntervalStyle','postgres',true), set_config('quote_all_identifiers','off',true)`, applicationSearchPath); err != nil {
		return fmt.Errorf("set schema initialization session settings: %w", err)
	}
	if _, err = tx.Exec(ctx, lockSQL); err != nil {
		return fmt.Errorf("lock database initialization: %w", err)
	}

	var hasMetadata bool
	if err = tx.QueryRow(ctx, `select to_regclass('public.schema_metadata') is not null`).Scan(&hasMetadata); err != nil {
		return fmt.Errorf("inspect database schema: %w", err)
	}
	if hasMetadata {
		if action == installOrUpgrade || action == bootstrapInitialAdmin {
			if err = upgradePreviousSchema(ctx, tx); err != nil {
				return err
			}
		}
		if err = checkInstalledSchema(ctx, tx); err != nil {
			return err
		}
		if err = ensureNotificationIncarnation(ctx, tx, action == installOrUpgrade); err != nil {
			return err
		}
		if action == installOrUpgrade {
			if err = seedLegalPages(ctx, tx); err != nil {
				return fmt.Errorf("install missing legal pages: %w", err)
			}
			if err = upgradeMemberDefaults(ctx, tx); err != nil {
				return fmt.Errorf("upgrade member defaults: %w", err)
			}
		}
		if action == bootstrapInitialAdmin || action == bootstrapInstalled {
			if err = claimInitialAdmin(ctx, tx); err != nil {
				return err
			}
		}
	} else if action == checkOnly || action == bootstrapInstalled {
		return errors.New("database schema is not installed, run db-initialize before starting the application")
	} else if err = installEmptySchema(ctx, tx, action == bootstrapInitialAdmin); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit database initialization: %w", err)
	}
	return nil
}

func checkInstalledSchema(ctx context.Context, tx pgx.Tx) error {
	if err := verifyFKTriggers(ctx, tx); err != nil {
		return err
	}
	recorded, err := installedCatalogFingerprint(ctx, tx)
	if err != nil {
		return err
	}
	current, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if current != recorded {
		return errors.New("database catalog differs from its installed baseline")
	}
	return nil
}

// The DDL is immutable for the lifetime of the binary. Avoid regenerating it
// on every sample of the primary database.
var compiledDefinition = sync.OnceValue(func() string {
	return definitionFingerprint(schemaInstallationStatements())
})

// SchemaDefinition returns the canonical DDL fingerprint compiled into this binary.
func SchemaDefinition() string { return compiledDefinition() }

const readSchemaMetadata = ` from public.schema_metadata
	where singleton and (select count(*) from public.schema_metadata)=1`

// CheckSchemaGeneration is the cheap runtime check. It uses one statement and
// never waits on the migration lock. Startup and recovery still need the full
// VerifySchema check before a replica may serve traffic.
func CheckSchemaGeneration(ctx context.Context, db schemaQueryer) error {
	var generation int
	var definition string
	var incarnation, writable, available bool
	err := db.QueryRow(ctx, `select generation, definition_fingerprint,
		exists(select 1 from public.notification_incarnation where cluster_id=(select system_identifier from pg_catalog.pg_control_system()) and relation_oid=tableoid and installed_xid=xmin), not pg_catalog.pg_is_in_recovery() and pg_catalog.current_setting('transaction_read_only')='off',
		pg_catalog.pg_try_advisory_xact_lock_shared(pg_catalog.hashtext('mcmods-cn-schema-migrations'))`+
		readSchemaMetadata).Scan(&generation, &definition, &incarnation, &writable, &available)
	if err != nil {
		return fmt.Errorf("read primary database schema: %w", err)
	}
	if !incarnation {
		return errors.New("notification restore requires offline db-initialize")
	}
	if !writable {
		return errors.New("primary database is read-only")
	}
	if !available {
		return errors.New("database schema maintenance is in progress")
	}
	return checkDefinition(generation, definition)
}

func checkDefinition(generation int, definition string) error {
	if generation != schemaGeneration {
		return fmt.Errorf("database schema generation %d is incompatible with generation %d", generation, schemaGeneration)
	}
	if definition != compiledDefinition() {
		return errors.New("installed schema definition differs from the application's baseline")
	}
	return nil
}

// Repair commands can verify the installed definition before looking at the
// database objects they are meant to restore.
func installedCatalogFingerprint(ctx context.Context, db schemaQueryer) (string, error) {
	var generation int
	var definition, recorded string
	if err := db.QueryRow(ctx, `select generation,definition_fingerprint,catalog_fingerprint`+
		readSchemaMetadata).Scan(&generation, &definition, &recorded); err != nil {
		return "", fmt.Errorf("read installed schema fingerprint: %w", err)
	}
	if err := checkDefinition(generation, definition); err != nil {
		return "", err
	}
	return recorded, nil
}

func claimInitialAdmin(ctx context.Context, tx pgx.Tx) error {
	claimed, err := tx.Exec(ctx, `update public.schema_metadata set admin_bootstrapped=true where singleton and not admin_bootstrapped`)
	if err != nil {
		return fmt.Errorf("claim initial administrator: %w", err)
	}
	if claimed.RowsAffected() != 1 {
		return errors.New("the initial administrator has already been bootstrapped")
	}
	return seedBootstrapAdmin(ctx, tx)
}

func installEmptySchema(ctx context.Context, tx pgx.Tx, bootstrapAdmin bool) error {
	var hasPublic, hasObjects bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from pg_namespace where nspname='public'), exists(
		select 1 from pg_class where relnamespace=to_regnamespace('public')
		union all select 1 from pg_proc where pronamespace=to_regnamespace('public')
		union all select 1 from pg_type where typnamespace=to_regnamespace('public')
		union all select 1 from pg_extension where extnamespace=to_regnamespace('public')
	)`).Scan(&hasPublic, &hasObjects); err != nil {
		return fmt.Errorf("inspect blank application schema: %w", err)
	}
	if !hasPublic || hasObjects {
		return errors.New("database initialization requires an empty public schema or a recognized installation")
	}
	statements := schemaInstallationStatements()
	for index, statement := range statements {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("install schema generation %d statement %d: %w", schemaGeneration, index+1, err)
		}
	}
	if err := seedNewDatabase(ctx, tx); err != nil {
		return fmt.Errorf("seed new database: %w", err)
	}
	if bootstrapAdmin {
		if err := seedBootstrapAdmin(ctx, tx); err != nil {
			return fmt.Errorf("seed initial administrator: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, schemaMetadataDDL); err != nil {
		return fmt.Errorf("create schema metadata: %w", err)
	}
	fingerprint, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into schema_metadata(singleton,generation,definition_fingerprint,catalog_fingerprint,admin_bootstrapped)
		values(true,$1,$2,$3,$4)`, schemaGeneration, definitionFingerprint(statements), fingerprint, bootstrapAdmin); err != nil {
		return fmt.Errorf("record installed schema: %w", err)
	}
	return nil
}
