package searchindex

import (
	"context"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
)

func TestLoadServerDocumentsQueryIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to validate the server search projection against PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	poolConfig, err := pgxpool.ParseConfig(config.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 1
	poolConfig.MinConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	documents, err := NewWorker(pool, nil).loadServerDocuments(ctx, []int64{})
	if err != nil {
		t.Fatalf("load empty server search projection: %v", err)
	}
	if len(documents) != 0 {
		t.Fatalf("empty ID selection returned %d server documents", len(documents))
	}
	if _, err = pool.Exec(ctx, `
		create temporary table minecraft_servers (like public.minecraft_servers including all);
		create temporary table minecraft_server_mods (like public.minecraft_server_mods including all);
		create temporary table mods (like public.mods including all);
		create temporary table mod_identifiers (like public.mod_identifiers including all);
		create temporary table public_routes (like public.public_routes including all);
		create temporary table content_popularity_stats (like public.content_popularity_stats including all);
		insert into minecraft_servers(
			id,public_id,slug,address,normalized_address,handshake_host,connect_host,connect_port,
			name,primary_tag,submitted_by,review_status,last_online,created_at,updated_at,published_at
		) values(4242,'sperf021a','perf-021','perf.example:25565','perf.example:25565',
			'perf.example','127.0.0.1',25565,'Performance Server','technology',1,'approved',true,
			timestamptz '2025-01-02 03:04:05+00',timestamptz '2025-02-03 04:05:06+00',timestamptz '2025-01-03 03:04:05.123456+00');
		insert into public_routes(id,public_id,entity_type,internal_id,canonical_path)
		values(7171,'rperf021a','minecraft_server',4242,'/servers/sperf021a');
		insert into content_popularity_stats(
			object_route_id,heat_score,download_count,favorite_count,bayesian_rating,rating_count,view_count,comment_count
		) values(7171,12.345678,123,45,4.1250,17,678,9)`); err != nil {
		t.Fatal(err)
	}
	documents, err = NewWorker(pool, nil).loadServerDocuments(ctx, []int64{4242})
	if err != nil {
		t.Fatal(err)
	}
	if len(documents) != 1 {
		t.Fatalf("server documents=%d want 1", len(documents))
	}
	document := documents[0]
	for field, expected := range map[string]any{
		"internal_id": int64(4242),
		"created_at":  int64(1735873445123456), "updated_at": int64(1738555506000000),
		"heat_sort_asc": int64(24691356), "heat_sort_desc": int64(24691357),
		"download_count": int64(123), "favorite_count": int64(45), "rating_score": int64(41250),
		"rating_count": int64(17), "view_count": int64(678), "comment_count": int64(9),
	} {
		if document[field] != expected {
			t.Errorf("%s=%#v want %#v", field, document[field], expected)
		}
	}
}

func TestSearchProjectionBoundsMultilingualRowsBeforeTransfer(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires PostgreSQL for the document queries")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, config.Load().DB.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		create temporary table community_posts(id bigint,kind text,title text,body_markdown text,minecraft_versions text[],review_status text,status text,author_id bigint,published_at timestamptz,created_at timestamptz,published_revision_id bigint default 42);
		create temporary table community_post_translations(post_id bigint,locale text,title text,body_markdown text,source_revision_id bigint default 42,ai_task_id bigint default 2);
		create temporary table community_post_project_refs(id bigint,display_order int,target_type text,target_id bigint,post_id bigint);
		create temporary table public_routes(public_id text,entity_type text,internal_id bigint);
		create temporary table community_post_resource_refs(id bigint,display_order int,resource_id bigint,post_id bigint);
		create temporary table catalog_entities(id bigint,public_id text);
		create temporary table creators(id bigint,kind text,name text,description_markdown text,review_status text,created_by bigint,updated_at timestamptz);
		create temporary table creator_claims(id bigint,user_id bigint,creator_id bigint,status text);
		create temporary table content_localizations(subject_type text,subject_id bigint,locale text,content_markdown text);
		insert into community_posts values(1,'issue','原文','首发',array['A','A','B'],'approved','active',1,now(),now());
		insert into community_post_translations select 1,lpad(i::text,3,'0'),
			case when i<70 then '　原文　' else '译文'||i::text end,
			case when i<70 then '反复' else repeat('界',100000)||i::text end from generate_series(1,140) i;
        insert into community_post_project_refs values(1,2,'mod',1,1),(2,0,'mod',2,1),(3,1,'mod',2,1);
		insert into public_routes values('one','mod',1),('two','mod',2);
		insert into creators values(2,'author','名字','首发','approved',1,now());
		insert into content_localizations values('team',2,'en','unrelated');insert into content_localizations select 'author',2,locale,body_markdown from community_post_translations;
		insert into community_post_translations values(1,'001','stale glossary','old body',42,1),(1,'001','stale revision','old source',41,3);`)
	if err != nil {
		t.Fatal(err)
	}
	worker := &Worker{db: tx}
	posts, err := worker.loadCommunityDocuments(ctx, []int64{1})
	if err != nil || len(posts) != 1 {
		t.Fatalf("community projection: %v %v", len(posts), err)
	}
	titles := posts[0]["title"].([]string)
	bodies := posts[0]["body"].([]string)
	wantBodies := compactStrings([]string{"首发", "反复", strings.Repeat("界", 100000)})
	if len(titles) != searchDocumentArrayItemLimit || titles[0] != "原文" || titles[1] != "译文70" ||
		!slices.Equal(bodies, wantBodies) || !utf8.ValidString(bodies[len(bodies)-1]) ||
		!slices.Equal(posts[0]["project_ids"].([]string), []string{"two", "one"}) ||
		!slices.Equal(posts[0]["minecraft_versions"].([]string), []string{"A", "B"}) {
		t.Fatalf("incorrect projected titles, body lengths or references: titles=%v, body bytes=%d, refs=%v", titles, len(strings.Join(bodies, "")), posts[0]["project_ids"])
	}
	creators, err := worker.loadCreatorDocuments(ctx, []int64{2})
	if err != nil || len(creators) != 1 || !slices.Equal(creators[0]["text"].([]string), wantBodies) {
		t.Fatalf("creator projection mismatch: %v", err)
	}

	rows, err := tx.Query(ctx, communityDocumentsSQL, []int64{1}, searchDocumentArrayItemLimit, searchDocumentArrayByteLimit, searchTrimSpace)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatalf("missing SQL row: %v", rows.Err())
	}
	wireBytes := 0
	for _, field := range rows.RawValues() {
		wireBytes += len(field)
	}
	rows.Close()
	var sourceBytes int
	if err = tx.QueryRow(ctx, `select sum(octet_length(body_markdown)) from community_post_translations`).Scan(&sourceBytes); err != nil {
		t.Fatal(err)
	}
	if sourceBytes < 20<<20 || wireBytes >= 32<<10 {
		t.Fatalf("source bytes=%d, projected SQL row bytes=%d", sourceBytes, wireBytes)
	}
	t.Logf("source body bytes=%d, projected SQL row bytes=%d", sourceBytes, wireBytes)
}
