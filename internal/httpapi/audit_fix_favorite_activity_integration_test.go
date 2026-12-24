package httpapi

import (
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/activity"
	"net/http"
	"testing"
)

func auditFixFavoriteActivityFacts(t *testing.T, f test013Fixture) map[string]string {
	t.Helper()
	facts := f.facts(t)
	rows, err := f.db.Query(f.ctx, `select tablename from pg_tables where schemaname=current_schema() and (tablename like 'favorite%' or tablename like 'content_popularity%') order by tablename`)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, table := range names {
		var raw string
		if err = f.db.QueryRow(f.ctx, `select coalesce(jsonb_agg(to_jsonb(fact) order by to_jsonb(fact)::text),'[]'::jsonb)::text from `+pgx.Identifier{table}.Sanitize()+` fact`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		facts[table] = raw
	}
	return facts
}
func TestAuditFixCMP003FavoritesActivitySharesMembershipQuotaAndProjectionTransaction(t *testing.T) {
	f := newTEST013Fixture(t)
	recover := func(method, path string, body any, want int) []byte {
		t.Helper()
		auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], true)
		before := auditFixFavoriteActivityFacts(t, f)
		raw := f.require(t, f.editor, method, path, body, 500)
		auditFixRequireSpecificActivityError(t, raw, "failed to persist favorite activity")
		auditFixRequireProjectFactsUnchanged(t, before, auditFixFavoriteActivityFacts(t, f))
		auditFixInjectActivityFailure(t, f, f.userIDs[f.editor], false)
		return f.require(t, f.editor, method, path, body, want)
	}
	collection := decodeTEST022Data[favoriteCollectionSummary](t, recover(http.MethodPost, "/api/v1/users/me/favorite-collections", map[string]any{"name": "Atomic favorites", "isPublic": false}, 201))
	path := "/api/v1/users/me/favorite-collections/" + collection.ID
	recover(http.MethodPut, path, map[string]any{"name": "Atomic renamed", "isPublic": true}, 200)
	body := map[string]any{"entityType": "mod", "entityPublicId": f.modCode, "collectionIds": []string{collection.ID}}
	recover(http.MethodPut, "/api/v1/users/me/favorites", body, 200)
	f.require(t, f.editor, http.MethodPut, "/api/v1/users/me/favorites", body, 200)
	for _, operation := range []string{"remove", "add"} {
		delta := map[string]any{"entityType": "mod", "entityPublicId": f.modCode, "addCollectionIds": []string{}, "removeCollectionIds": []string{}}
		delta[operation+"CollectionIds"] = []string{collection.ID}
		recover(http.MethodPatch, "/api/v1/users/me/favorites", delta, 200)
		f.require(t, f.editor, http.MethodPatch, "/api/v1/users/me/favorites", delta, 200)
	}
	recover(http.MethodDelete, path, nil, 204)
	var collections, items int
	if err := f.db.QueryRow(f.ctx, `select (select count(*) from favorite_collections where public_id=$1),(select count(*) from favorite_collection_items item join favorite_collections collection on collection.id=item.collection_id where collection.user_id=$2)`, collection.ID, f.userIDs[f.editor]).Scan(&collections, &items); err != nil || collections != 0 || items != 0 {
		t.Fatalf("deleted favorite collection/items=%d/%d err=%v", collections, items, err)
	}
	var creates, edits, deletes int
	if err := f.db.QueryRow(f.ctx, `select count(*) filter(where action_id=$2),count(*) filter(where action_id=$3),count(*) filter(where action_id=$4) from activity_event_outbox where user_id=$1 and object_type_id=$5`, f.userIDs[f.editor], activity.ActionCreate, activity.ActionEdit, activity.ActionDelete, activity.ObjectUser).Scan(&creates, &edits, &deletes); err != nil || creates != 1 || edits != 4 || deletes != 1 {
		t.Fatalf("favorite activity create/edit/delete=%d/%d/%d want1/4/1 err=%v", creates, edits, deletes, err)
	}
}

func TestWave06FavoriteExplicitClearIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	const path = "/api/v1/users/me/favorites"
	collection := decodeTEST022Data[favoriteCollectionSummary](t, f.require(t, f.editor, http.MethodPost, "/api/v1/users/me/favorite-collections", map[string]any{"name": "Explicit clear"}, 201))
	body := map[string]any{"entityType": "mod", "entityPublicId": f.modCode, "collectionIds": []string{collection.ID}}
	if _, err := f.db.Exec(f.ctx, `create sequence w06_attempt;
 create function w06_serialization_failure() returns trigger language plpgsql as $$begin if nextval('w06_attempt')=1 then raise exception 'serialization test' using errcode='40001';end if;return new;end$$;
 create trigger w06_first_failure before insert on favorite_collection_items for each row execute function w06_serialization_failure()`); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, http.MethodPut, path, body, 200)
	var attempts int
	if err := f.db.QueryRow(f.ctx, `select last_value from w06_attempt`).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatalf("retry attempts=%d err=%v", attempts, err)
	}
	count := func(want int) {
		t.Helper()
		var n int
		if err := f.db.QueryRow(f.ctx, `select count(*) from favorite_collection_items i join favorite_collections c on c.id=i.collection_id where c.public_id=$1`, collection.ID).Scan(&n); err != nil || n != want {
			t.Fatalf("items=%d want=%d err=%v", n, want, err)
		}
	}
	before := auditFixFavoriteActivityFacts(t, f)
	delete(body, "collectionIds")
	f.require(t, f.editor, http.MethodPut, path, body, 400)
	f.require(t, f.editor, http.MethodPatch, path, body, 400)
	body["collectionIds"] = nil
	f.require(t, f.editor, http.MethodPut, path, body, 400)
	count(1)
	auditFixRequireProjectFactsUnchanged(t, before, auditFixFavoriteActivityFacts(t, f))
	body["collectionIds"] = []string{}
	f.require(t, f.editor, http.MethodPut, path, body, 200)
	count(0)
	before = auditFixFavoriteActivityFacts(t, f)
	f.require(t, f.editor, http.MethodPut, path, body, 200)
	count(0)
	auditFixRequireProjectFactsUnchanged(t, before, auditFixFavoriteActivityFacts(t, f))

	const base = "/api/v1/users/me/favorite-collections/"
	f.require(t, f.editor, http.MethodGet, base+"zzzzzzzzz/items", nil, 404)
	var defaultID string
	if err := f.db.QueryRow(f.ctx, "select public_id from favorite_collections where user_id=$1 and is_default", f.userIDs[f.editor]).Scan(&defaultID); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, http.MethodPut, base+defaultID, map[string]any{"name": "new default"}, 409)
	f.require(t, f.editor, http.MethodPut, base+defaultID, map[string]any{"isPublic": true}, 200)
	if _, err := f.db.Exec(f.ctx, `insert into favorite_collection_items(collection_id,entity_type,entity_id) select id,'mod',$2 from favorite_collections where public_id=$1`, collection.ID, f.otherModID); err != nil {
		t.Fatal(err)
	}
	route := base + collection.ID + "/unavailable"
	f.require(t, f.otherEditor, http.MethodDelete, route, nil, 404)
	for _, step := range []struct {
		review, method string
		want           int
	}{{"rejected", "GET", 1}, {"approved", "DELETE", 0}, {"rejected", "DELETE", 1}, {"rejected", "DELETE", 0}} {
		if _, err := f.db.Exec(f.ctx, `update mods set review_status=$1,submitted_by=$2 where id=$3`, step.review, f.userIDs[f.otherEditor], f.otherModID); err != nil {
			t.Fatal(err)
		}
		got := decodeTEST022Data[map[string]int](t, f.require(t, f.editor, step.method, route, nil, 200))
		if len(got) != 1 || got["count"] != step.want {
			t.Fatalf("cleanup %+v returned %+v", step, got)
		}
	}
	count(0)
}
