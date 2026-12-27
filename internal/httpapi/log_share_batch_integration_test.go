package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestFileLogShareBatchReturnsEveryItemAndReusesCompletedSourcesIntegration(t *testing.T) {
	f := newTEST037Fixture(t)
	first := uploadTestLogFile(t, f, "one.log", []byte("first complete log\n"))
	second := uploadTestLogFile(t, f, "two.log", []byte("second complete log\n"))
	type batchResponse struct {
		Items []struct {
			FileID      string                  `json:"fileId"`
			PublicCode  string                  `json:"publicCode"`
			Status      string                  `json:"status"`
			Error       string                  `json:"error"`
			Reused      bool                    `json:"reused"`
			DuplicateOf *int                    `json:"duplicateOf"`
			Expiry      string                  `json:"expiresAt"`
			Unchanged   bool                    `json:"retentionUnchanged"`
			Preview     bool                    `json:"preview"`
			Entries     []logShareEntryMetadata `json:"entries"`
		} `json:"items"`
	}
	share := func(ids ...string) batchResponse {
		return decodeTEST022Data[batchResponse](t, f.require(t, f.editor, http.MethodPost, "/api/v1/log-shares/files",
			createFileLogSharesRequest{FileIDs: ids, RetentionDays: 30}, http.StatusMultiStatus))
	}
	preview := decodeTEST022Data[batchResponse](t, f.require(t, f.editor, http.MethodPost, "/api/v1/log-shares/files",
		createFileLogSharesRequest{FileIDs: []string{first}, RetentionDays: 30, Preview: true}, http.StatusMultiStatus))
	if len(preview.Items) != 1 || !preview.Items[0].Preview || len(preview.Items[0].Entries) != 1 || preview.Items[0].Entries[0].Name != "one.log" || preview.Items[0].PublicCode != "" {
		t.Fatalf("preview=%+v", preview)
	}
	all := share(first, second, strings.ToUpper(first)).Items
	if len(all) != 3 || all[0].Reused || all[2].DuplicateOf == nil || *all[2].DuplicateOf != 0 || !all[2].Reused || all[2].PublicCode != all[0].PublicCode || all[0].Expiry == "" {
		t.Fatalf("deduplication=%+v", all)
	}
	initial := all[:2]
	if len(initial) != 2 || initial[0].PublicCode == "" || initial[1].PublicCode == "" || initial[0].PublicCode == initial[1].PublicCode {
		t.Fatalf("two file shares were not created: %+v", initial)
	}
	for attempt := 0; attempt < 2; attempt++ {
		items := share(first, "missing001", second).Items
		if len(items) != 3 || items[0].FileID != first || items[0].PublicCode != initial[0].PublicCode || items[0].Status != "ready" || !items[0].Reused || !items[0].Unchanged || items[0].Expiry != initial[0].Expiry ||
			items[1].FileID != "missing001" || items[1].Status != "failed" || items[1].Error == "" ||
			items[2].FileID != second || items[2].PublicCode != initial[1].PublicCode || items[2].Status != "ready" || !items[2].Reused {
			t.Fatalf("attempt %d items=%+v", attempt, items)
		}
	}
	path := "/api/v1/log-shares/" + initial[0].PublicCode + "/expiry"
	body := map[string]any{"expiresAt": initial[0].Expiry, "retentionDays": 7}
	f.require(t, f.editor, http.MethodPut, path, body, http.StatusOK)
	f.require(t, f.editor, http.MethodPut, path, body, http.StatusConflict)
	var shares int
	if err := f.db.QueryRow(f.ctx, `select count(*) from log_shares where comment_scope_id is null`).Scan(&shares); err != nil || shares != 2 {
		t.Fatalf("standalone file shares=%d err=%v", shares, err)
	}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "oss.write")
	public := "/api/v1/log-shares/s/" + initial[0].PublicCode
	f.require(t, "", http.MethodGet, public, nil, 200)
	f.require(t, f.editor, http.MethodPatch, "/api/v1/admin/oss/files/"+first+"/scan", map[string]string{"status": "rejected"}, 200)
	for _, path := range []string{public, public + "/entries/0/content", public + "/download"} {
		f.require(t, "", http.MethodGet, path, nil, 404)
	}
	f.require(t, "", http.MethodGet, "/api/v1/log-shares/s/"+initial[1].PublicCode, nil, 200)
}
