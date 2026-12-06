package database

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestModContentCategoryDepthInvariantCoversSubtreeMovesIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to verify the category-depth invariant")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool := newBaselineTestDatabase(t, ctx)
	if err := InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var err error

	var actorID, modID, versionID, templateID int64
	if err = pool.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values('category_depth_actor','category-depth@example.invalid','test-only',true) returning id`).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,review_status,submitted_by)
		values('depth0001','category-depth','Category depth','approved',$1) returning id`, actorID).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,status,created_by,updated_by)
		values($1,'Depth invariant','active',$2,$2) returning id`, modID, actorID).Scan(&versionID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `select id from mod_content_templates where builtin and status='active' order by id limit 1`).Scan(&templateID); err != nil {
		t.Fatal(err)
	}

	insertSection := func(parentID *int64, ordinal int) int64 {
		t.Helper()
		var sectionID int64
		if err := pool.QueryRow(ctx, `insert into mod_content_sections(
			mod_id,version_id,template_id,parent_id,display_mode,ordinal,status,created_by,updated_by)
			values($1,$2,$3,$4,'compact',$5,'active',$6,$6) returning id`,
			modID, versionID, templateID, parentID, ordinal, actorID).Scan(&sectionID); err != nil {
			t.Fatal(err)
		}
		return sectionID
	}
	parent := func(id int64) *int64 { return &id }

	rootID := insertSection(nil, 0)
	a1 := insertSection(parent(rootID), 0)
	a2 := insertSection(parent(a1), 0)
	_ = insertSection(parent(a2), 0)
	b1 := insertSection(parent(rootID), 1)
	b2 := insertSection(parent(b1), 0)

	if _, err = pool.Exec(ctx, `update mod_content_sections set parent_id=$2 where id=$1`, a1, b2); err == nil {
		t.Fatal("moving a category with descendants into a fifth-level result unexpectedly succeeded")
	}
	var actualParentID int64
	if err = pool.QueryRow(ctx, `select parent_id from mod_content_sections where id=$1`, a1).Scan(&actualParentID); err != nil {
		t.Fatal(err)
	}
	if actualParentID != rootID {
		t.Fatalf("rejected subtree move changed parent to %d; want %d", actualParentID, rootID)
	}

	c1 := insertSection(parent(rootID), 2)
	c2 := insertSection(parent(c1), 0)
	c3 := insertSection(parent(c2), 0)
	c4 := insertSection(parent(c3), 0)
	if _, err = pool.Exec(ctx, `insert into mod_content_sections(
		mod_id,version_id,template_id,parent_id,display_mode,ordinal,status,created_by,updated_by)
		values($1,$2,$3,$4,'compact',0,'active',$5,$5)`, modID, versionID, templateID, c4, actorID); err == nil {
		t.Fatal("direct fifth-level category insert unexpectedly succeeded")
	}

	t.Run("concurrent reciprocal moves", func(t *testing.T) {
		deadline, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		left, right := insertSection(nil, 1), insertSection(nil, 2)
		var path string
		if err := pool.QueryRow(deadline, "show search_path").Scan(&path); err != nil {
			t.Fatal(err)
		}
		other, err := pgx.ConnectConfig(deadline, pool.Config().ConnConfig.Copy())
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close(ctx)
		if _, err = other.Exec(deadline, "select set_config('search_path',$1,false)", path); err != nil {
			t.Fatal(err)
		}
		first, err := pool.Begin(deadline)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Rollback(ctx)
		move := "update mod_content_sections set parent_id=$2,ordinal=0 where id=$1"
		if _, err = first.Exec(deadline, move, left, right); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := other.Exec(deadline, move, right, left); done <- err }()
		for {
			var blocked bool
			if err = first.QueryRow(deadline, "select pg_backend_pid()=any(pg_blocking_pids($1))", other.PgConn().PID()).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("peer completed before first commit: %v", err)
			case <-time.After(5 * time.Millisecond):
			}
		}
		if err = first.Commit(deadline); err != nil {
			t.Fatal(err)
		}
		if err = <-done; err == nil || deadline.Err() != nil {
			t.Fatalf("reciprocal move: %v (deadline %v)", err, deadline.Err())
		}
		var rooted bool
		if err = pool.QueryRow(deadline, "select l.parent_id=r.id and r.parent_id is null from mod_content_sections l,mod_content_sections r where l.id=$1 and r.id=$2", left, right).Scan(&rooted); err != nil || !rooted {
			t.Fatalf("invalid final tree: %v %v", rooted, err)
		}
	})
	var maximumDepth int
	if err = pool.QueryRow(ctx, `with recursive tree as (
		select id,0 depth from mod_content_sections where id=$1
		union all
		select child.id,parent.depth+1 from mod_content_sections child join tree parent on child.parent_id=parent.id
	)
	select max(depth) from tree`, rootID).Scan(&maximumDepth); err != nil {
		t.Fatal(err)
	}
	if maximumDepth != 4 {
		t.Fatalf("maximum category depth=%d want 4", maximumDepth)
	}
}
