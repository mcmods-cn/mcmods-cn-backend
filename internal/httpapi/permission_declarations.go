package httpapi

import (
	"context"
	"errors"
	"log"
	"mcmods-cn-backend/internal/database"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	applicationPermissionDescription = "Permission declared by application code"
	assignedPermissionDescription    = "自动创建的变量/数值权限节点"
)

type permissionDeclarationStore interface {
	databaseQuery
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// A conflict-only INSERT would still fire the statement-level RBAC generation
// trigger. A warm startup only reads the registered names. A shop mutation
// passes its own transaction, so creation of new names follows the item commit.
func ensurePermissionNodes(ctx context.Context, db permissionDeclarationStore, description string, codes []string) error {
	codes = normalizeCodes(codes)
	if len(codes) == 0 {
		return nil
	}
	var missing []string
	if err := db.QueryRow(ctx, `select array(select c.code from unnest($1::text[]) as c(code)
		where not exists(select 1 from permissions p where p.code=c.code) order by c.code)`, codes).Scan(&missing); err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	_, err := db.Exec(ctx, `insert into permissions(code,module,name,description)
		select code,split_part(code,'.',1),code,$2
		from unnest($1::text[]) as c(code) order by code on conflict(code) do nothing`, missing, description)
	return err
}

func (s *Server) startPermissionRegistration(parent context.Context, codes []string) {
	ctx, cancel := context.WithCancel(parent)
	s.stopRegistration = cancel
	s.registrationDone = make(chan struct{})
	register := func() bool {
		attempt, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		missing := int64(len(codes))
		err := ensurePermissionNodes(attempt, s.db, applicationPermissionDescription, codes)
		if err == nil {
			err = s.db.QueryRow(attempt, `select count(*) from unnest($1::text[]) c(code) where not exists(select 1 from permissions p where p.code=c.code)`, codes).Scan(&missing)
			if err == nil && missing != 0 {
				err = errors.New("permission catalog incomplete")
			}
		}
		s.permissionCatalogMissing.Store(missing)
		if err != nil {
			s.permissionCatalogFailures.Add(1)
			log.Print(database.RedactedError("register HTTP route permissions", err))
		}
		return err == nil
	}
	if register() {
		close(s.registrationDone)
		return
	}
	go func() {
		defer close(s.registrationDone)
		for backoff := time.Second; ; backoff = min(2*backoff, time.Minute) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				if register() {
					return
				}
			}
		}
	}()
}
