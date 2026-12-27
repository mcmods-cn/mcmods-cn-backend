package searchindex

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type activation struct {
	Kind, Name, Old string
	Version         int
}

// All methods below run under the projection writer lease. A later drain
// cannot acknowledge jobs against the old alias while a PUT is unresolved.
func (w *Worker) resumeActivations(ctx context.Context) error {
	if err := w.ensureProjectionVersionNotSuperseded(ctx); err != nil {
		return err
	}
	rows, err := w.db.Query(ctx, `select collection_kind,collection_name,previous_target,schema_version
 from search_index_collections where phase='activating'`)
	if err != nil {
		return err
	}
	pending, err := pgx.CollectRows(rows, pgx.RowToStructByPos[activation])
	if err != nil {
		return err
	}
	for _, a := range pending {
		if a.Version > w.projectionVersion {
			return errSearchProjectionVersionSuperseded
		}
		if err = w.activateCollection(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) ownsName(a activation) bool {
	if _, err := registeredCollection(a.Kind); err != nil {
		return false
	}
	prefix := w.client.Alias(a.Kind) + "_v" + strconv.Itoa(a.Version) + "_"
	suffix, ok := strings.CutPrefix(a.Name, prefix)
	if !ok || len(suffix) != 24 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

func (w *Worker) activateCollection(ctx context.Context, a activation) error {
	if !w.ownsName(a) {
		return errors.New("foreign search activation intent")
	}
	alias := w.client.Alias(a.Kind)
	target, err := w.client.AliasTarget(ctx, alias)
	if err != nil && !isStatus(err, 404) {
		return err
	}
	reg, _ := registeredCollection(a.Kind)
	if a.Version == w.projectionVersion {
		valid, err := w.client.matchesSchema(ctx, a.Name, reg.schema)
		if err != nil {
			return err
		}
		if valid {
			valid, err = w.markerCurrent(ctx, a.Name)
			if err != nil {
				return err
			}
		}
		if !valid {
			if err = w.retireIntent(ctx, a); err != nil {
				return err
			}
			return errors.New("candidate collection missing or incompatible")
		}
	}
	if target != a.Name {
		if a.Version < w.projectionVersion || target != a.Old {
			// A third target appeared. Rebuild from a fresh snapshot, never delete
			// the observed target on the strength of an alias alone.
			if err = w.retireIntent(ctx, a); err != nil {
				return err
			}
			return errors.New("search alias changed during activation")
		}
		putErr := w.client.UpsertAlias(ctx, alias, a.Name)
		// Even a timed-out PUT may have committed. Retain the intent and both
		// collections unless a read under this lease proves the new target.
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		observed, readErr := w.client.AliasTarget(check, alias)
		cancel()
		if readErr != nil || observed != a.Name {
			return errors.Join(fmt.Errorf("unconfirmed %s alias", a.Kind), putErr, readErr)
		}
	}
	tx, err := w.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `insert into search_index_state(collection_kind,schema_version,collection_name,rebuilt_at)
 values($1,$2,$3,now()) on conflict(collection_kind) do update set
 schema_version=excluded.schema_version,collection_name=excluded.collection_name,rebuilt_at=excluded.rebuilt_at
 where search_index_state.schema_version<=excluded.schema_version`, a.Kind, a.Version, a.Name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errSearchProjectionVersionSuperseded
	}
	tag, err = tx.Exec(ctx, `update search_index_collections set phase='retired',updated_at=now()
 where collection_kind=$1 and collection_name=$2 and phase='active'`, a.Kind, a.Old)
	if err != nil {
		return err
	}
	if a.Old != "" && a.Old != a.Name && tag.RowsAffected() == 0 {
		log.Printf("unregistered previous Typesense target for %s retained", a.Kind)
	}
	tag, err = tx.Exec(ctx, `update search_index_collections set phase='active',updated_at=now()
 where collection_name=$1 and phase='activating'`, a.Name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("missing search activation intent")
	}
	if _, err = tx.Exec(ctx, `update search_index_rebuild_progress set status='complete',last_error='',updated_at=now()
 where collection_kind=$1 and collection_name=$2`, a.Kind, a.Name); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (w *Worker) retireIntent(ctx context.Context, a activation) error {
	_, err := w.db.Exec(ctx, `update search_index_collections set phase='retired',updated_at=now() where collection_name=$1 and phase='activating'`, a.Name)
	return err
}

func (w *Worker) collectRetired(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if err := w.withSearchProjectionLease(ctx, false, func(l *Worker) error { return l.collectUnreferenced(ctx) }); err != nil {
		log.Printf("Typesense cleanup deferred: %s", searchFailure(err))
	}
}

func (w *Worker) collectUnreferenced(ctx context.Context) error {
	// A building row observed under a fresh writer lease was abandoned.
	if _, err := w.db.Exec(ctx, `update search_index_collections set phase='retired',updated_at=now() where phase='building'`); err != nil {
		return err
	}
	rows, err := w.db.Query(ctx, `select collection_kind,collection_name,previous_target,schema_version
 from search_index_collections c where phase='retired' and updated_at<now()-interval '1 hour'
 and not exists(select from search_index_state s where s.collection_name=c.collection_name)
 and not exists(select from search_index_collections a where a.phase='activating' and a.previous_target=c.collection_name)
 order by updated_at limit 8`)
	if err != nil {
		return err
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[activation])
	if err != nil {
		return err
	}
	for _, a := range candidates {
		// Rotate protected entries out of the bounded window. Otherwise eight
		// externally referenced targets could permanently starve later cleanup.
		if _, err = w.db.Exec(ctx, `update search_index_collections set updated_at=now()
			where phase='retired' and collection_name=$1`, a.Name); err != nil {
			return err
		}
		if !w.ownsName(a) {
			log.Printf("foreign Typesense collection retained for kind %q", a.Kind)
			continue
		}
		var response struct {
			Aliases []struct {
				Name       string `json:"name"`
				Collection string `json:"collection_name"`
			} `json:"aliases"`
		}
		if err = w.client.request(ctx, http.MethodGet, "/aliases", nil, nil, &response); err != nil {
			return err
		}
		if response.Aliases == nil {
			return errors.New("missing alias list")
		}
		used := false
		for _, alias := range response.Aliases {
			if alias.Collection == "" || alias.Name == "" {
				return errors.New("incomplete alias list")
			}
			if alias.Collection == a.Name || alias.Name == a.Name {
				used = true
			}
		}
		if used {
			continue
		}
		if err = w.client.DeleteCollection(ctx, a.Name); err != nil {
			return err
		}
		if _, err = w.db.Exec(ctx, `with forgotten as (delete from search_checkpoints where collection_name=$1) delete from search_index_collections where collection_name=$1 and phase='retired'`, a.Name); err != nil {
			return err
		}
	}
	return nil
}
