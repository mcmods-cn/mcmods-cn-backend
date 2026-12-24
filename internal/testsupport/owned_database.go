package testsupport

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Callers supply an isolated name prefix, pool configuration and cleanup lifetime.
type DatabaseScope struct{ Prefix string }

type DatabaseIdentity struct {
	Name   string
	OID    uint32
	Owner  string
	Marker string
}

type DatabaseAdmin interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

var databasePrefixPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}_$`)
var databaseSuffixPattern = regexp.MustCompile(`^[0-9]+$`)
var databaseNoncePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var ErrDatabaseOwnership = errors.New("refuse test database cleanup: original ownership is unknown or changed")

func (scope DatabaseScope) MarkerPrefix() string {
	return "mcmods-testdb-owned:" + scope.Prefix + ":"
}

func (scope DatabaseScope) validIdentity(identity DatabaseIdentity) bool {
	if !databasePrefixPattern.MatchString(scope.Prefix) || identity.OID == 0 || identity.Owner == "" {
		return false
	}
	if len(identity.Name) > 63 || !strings.HasPrefix(identity.Name, scope.Prefix) || !databaseSuffixPattern.MatchString(strings.TrimPrefix(identity.Name, scope.Prefix)) {
		return false
	}
	return strings.HasPrefix(identity.Marker, scope.MarkerPrefix()) && databaseNoncePattern.MatchString(strings.TrimPrefix(identity.Marker, scope.MarkerPrefix()))
}

func ReadDatabaseIdentity(ctx context.Context, admin DatabaseAdmin, name string) (DatabaseIdentity, bool, error) {
	identity := DatabaseIdentity{Name: name}
	err := admin.QueryRow(ctx, `select oid,pg_catalog.pg_get_userbyid(datdba),coalesce(pg_catalog.shobj_description(oid,'pg_database'),'') from pg_catalog.pg_database where datname=$1`, name).Scan(&identity.OID, &identity.Owner, &identity.Marker)
	if errors.Is(err, pgx.ErrNoRows) {
		return identity, false, nil
	}
	return identity, err == nil, err
}

func CreateOwnedDatabase(ctx context.Context, admin DatabaseAdmin, scope DatabaseScope) (DatabaseIdentity, error) {
	return createDatabase(ctx, admin, scope, "")
}

// CloneOwnedDatabase only copies a sealed, fully identified fixture. The new
// database gets its own independent name, OID and cleanup nonce.
func CloneOwnedDatabase(ctx context.Context, admin DatabaseAdmin, scope DatabaseScope, template DatabaseIdentity) (DatabaseIdentity, error) {
	if !scope.validIdentity(template) {
		return DatabaseIdentity{}, ErrDatabaseOwnership
	}
	actual, exists, err := ReadDatabaseIdentity(ctx, admin, template.Name)
	if err != nil || !exists || actual != template {
		return DatabaseIdentity{}, errors.Join(ErrDatabaseOwnership, err)
	}
	var sealed bool
	if err = admin.QueryRow(ctx, `select not datallowconn and datdba=current_user::regrole from pg_catalog.pg_database where oid=$1`, template.OID).Scan(&sealed); err != nil || !sealed {
		return DatabaseIdentity{}, errors.Join(ErrDatabaseOwnership, err)
	}
	return createDatabase(ctx, admin, scope, " template "+pgx.Identifier{template.Name}.Sanitize())
}

func createDatabase(ctx context.Context, admin DatabaseAdmin, scope DatabaseScope, options string) (DatabaseIdentity, error) {
	identity := DatabaseIdentity{}
	if !databasePrefixPattern.MatchString(scope.Prefix) {
		return identity, ErrDatabaseOwnership
	}
	// Separate processes can observe the very same system clock tick. Keep
	// the numeric scope guard and use randomness independent of the marker.
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return identity, err
	}
	identity.Name = fmt.Sprintf("%s%d", scope.Prefix, binary.BigEndian.Uint64(suffix[:]))
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return identity, err
	}
	identity.Marker = scope.MarkerPrefix() + hex.EncodeToString(nonce[:])
	if err := admin.QueryRow(ctx, `select current_user::pg_catalog.text`).Scan(&identity.Owner); err != nil {
		return identity, err
	}
	if _, err := admin.Exec(ctx, "create database "+pgx.Identifier{identity.Name}.Sanitize()+options); err != nil {
		return identity, err
	}
	actual, exists, err := ReadDatabaseIdentity(ctx, admin, identity.Name)
	if err != nil || !exists || actual.Owner != identity.Owner || actual.OID == 0 || actual.Marker != "" {
		// No later cleanup is authorized by a name or a partial CREATE receipt.
		return identity, fmt.Errorf("created test database but original identity was not recorded: %w", errors.Join(ErrDatabaseOwnership, err))
	}
	identity.OID = actual.OID
	// The prefix and hex nonce above are validated, internally generated values.
	if _, err = admin.Exec(ctx, "comment on database "+pgx.Identifier{identity.Name}.Sanitize()+" is '"+identity.Marker+"'"); err != nil {
		return identity, fmt.Errorf("created test database but its ownership nonce was not persisted: %w", err)
	}
	actual, exists, err = ReadDatabaseIdentity(ctx, admin, identity.Name)
	if err != nil || !exists || actual != identity || !scope.validIdentity(identity) {
		return identity, fmt.Errorf("created test database but complete ownership could not be confirmed: %w", errors.Join(ErrDatabaseOwnership, err))
	}
	return identity, nil
}

func DropOwnedDatabase(ctx context.Context, admin DatabaseAdmin, scope DatabaseScope, expected DatabaseIdentity) error {
	if !scope.validIdentity(expected) {
		return ErrDatabaseOwnership
	}
	actual, exists, err := ReadDatabaseIdentity(ctx, admin, expected.Name)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDatabaseOwnership, err)
	}
	if !exists || actual != expected {
		return ErrDatabaseOwnership
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// A live connection is an explicit failure; never terminate it for cleanup.
	if _, err = admin.Exec(ctx, "drop database "+pgx.Identifier{expected.Name}.Sanitize()); err != nil {
		return err
	}
	_, exists, err = ReadDatabaseIdentity(ctx, admin, expected.Name)
	if err != nil || exists {
		return fmt.Errorf("ordinary test database removal was not confirmed: %w", errors.Join(ErrDatabaseOwnership, err))
	}
	return nil
}

func CloseOwnedPool(ctx context.Context, pool interface{ Close() }) error {
	closed := make(chan struct{})
	go func() { pool.Close(); close(closed) }()
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("owned test pool did not close: %w", ctx.Err())
	}
}

func CleanupOwnedDatabase(ctx context.Context, admin DatabaseAdmin, scope DatabaseScope, expected DatabaseIdentity, closeOwn func(context.Context) error) error {
	if closeOwn != nil {
		if err := closeOwn(ctx); err != nil {
			return err
		}
	}
	return DropOwnedDatabase(ctx, admin, scope, expected)
}
