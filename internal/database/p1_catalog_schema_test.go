package database

import (
	"testing"
)

func TestCatalogP1BackfillsEmptySlugsWithoutCollisionsIntegration(t *testing.T) {
	ctx := t.Context()
	db := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `alter table simple_projects drop constraint simple_projects_nonempty_slug;
		insert into simple_projects(public_id,project_type,slug,primary_name) values
		('p10000001','plugin','','Recovered'),('p10000002','plugin','p10000001','Taken')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		for _, stmt := range catalogP1RepairStatements() {
			if _, err := db.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	var slug, path string
	if err := db.QueryRow(ctx, `select s.slug,r.canonical_path from simple_projects s join public_routes r on r.public_id=s.public_id where s.public_id='p10000001'`).Scan(&slug, &path); err != nil || slug != "p10000001-1" || path != "/plugins/"+slug {
		t.Fatalf("slug=%q path=%q err=%v", slug, path, err)
	}
	if _, err := db.Exec(ctx, `update simple_projects set slug='' where public_id='p10000001'`); err == nil {
		t.Fatal("empty slug accepted after repair")
	}
}
