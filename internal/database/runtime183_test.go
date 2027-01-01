package database

import "testing"

func TestF03Generation182Upgrade(t *testing.T) {
	verifyCommunityUpgrade(t, 182, generation182Definition, 3)
}
func TestF05Generation183Upgrade(t *testing.T) {
	verifyCommunityUpgrade(t, 183, generation183Definition, 2)
}
func TestGeneration184Upgrade(t *testing.T) {
	verifyCommunityUpgrade(t, 184, generation184Definition, 1)
}
func verifyCommunityUpgrade(t *testing.T, source int, definition string, steps int) {
	statements := schemaInstallationStatements()
	if statements[len(statements)-1] != projectFiles185 || statements[len(statements)-2] != community184 || statements[len(statements)-3] != runtime183 {
		t.Fatal("unexpected migration order")
	}
	previous := statements[:len(statements)-steps]
	if definitionFingerprint(previous) != definition {
		t.Fatalf("generation %d definition drift", source)
	}
	ctx := t.Context()
	pool := newBaselineTestDatabase(t, ctx)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for i, sql := range previous {
		if _, err = tx.Exec(ctx, sql); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	if err = seedNewDatabase(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if source == 184 {
		// Emulate a populated pre-upgrade database, including an existing
		// draft and an explicitly denied developer permission.
		if _, err = tx.Exec(ctx, `delete from site_pages where code='privacy';
		update site_page_translations set title='Custom',status='draft',revision=5,published_revision=0
		  where page_id=(select id from site_pages where code='terms') and locale='en-US';
		delete from site_page_translations where page_id=(select id from site_pages where code='terms') and locale='ja-JP';
		update role_permissions set allow=false where role_id=(select id from roles where code='project_developer.[ProjectID]')
		 and permission_id=(select id from permissions where code='project.download.upload.<projectID>')`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Exec(ctx, schemaMetadataDDL); err != nil {
		t.Fatal(err)
	}
	fp, err := catalogFingerprint(ctx, tx, "public")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `insert into schema_metadata values(true,$1,$2,$3,false,now())`, source, definition, fp); err != nil {
		t.Fatal(err)
	}
	// A logical restore must pass the operator's preflight before it can
	// rebase notification receipts and enter the normal upgrade path.
	if err = checkUpgradeSource(ctx, tx, source); err != nil {
		t.Fatalf("generation %d restore preflight: %v", source, err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = InitializeOrUpgrade(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if source == 184 {
		var ok bool
		err = pool.QueryRow(ctx, `select exists(select from site_page_translations t join site_pages p on t.page_id=p.id
		 where p.code='terms' and locale='en-US' and title='Custom' and revision=5 and t.status='draft' and t.published_revision=0)
		and 15=(select count(*) from site_page_translations t join site_pages p on p.id=t.page_id where p.code in ('privacy','terms') and t.published_revision=1)
		and exists(select from role_permissions rp join roles r on r.id=rp.role_id join permissions p on p.id=rp.permission_id
		  where r.code='project_developer.[ProjectID]' and p.code='project.download.upload.<projectID>' and not rp.allow)`).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("existing site page, missing translations or developer deny not preserved: %v", err)
		}
	}
	if err = VerifySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
}
