package searchindex

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/config"
)

var ErrUnavailable = errors.New("typesense search is unavailable")

type Client struct {
	unhealthy   atomic.Pointer[map[string]bool]
	config      config.TypesenseConfig
	http        *http.Client
	ready       atomic.Bool
	readerUntil atomic.Int64
}

type Field struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Facet    bool   `json:"facet,omitempty"`
	Infix    bool   `json:"infix,omitempty"`
	Index    *bool  `json:"index,omitempty"`
	Sort     *bool  `json:"sort,omitempty"`
	Optional bool   `json:"optional,omitempty"`
}

type CollectionSchema struct {
	Name                string  `json:"name"`
	Fields              []Field `json:"fields"`
	DefaultSortingField string  `json:"default_sorting_field,omitempty"`
}

type SearchRequest struct {
	Collection string
	Query      string
	QueryBy    []string
	FilterBy   string
	SortBy     string
	FacetBy    []string
	Infix      []string
	Page       int
	PerPage    int
}

type SearchResult struct {
	IDs    []int64
	Hits   []SearchHit
	Found  int
	Facets map[string]map[string]int
}

type SearchHit struct {
	InternalID    int64 `json:"internal_id"`
	CreatedAt     int64 `json:"created_at"`
	UpdatedAt     int64 `json:"updated_at"`
	HeatSortAsc   int64 `json:"heat_sort_asc"`
	HeatSortDesc  int64 `json:"heat_sort_desc"`
	DownloadCount int64 `json:"download_count"`
	FavoriteCount int64 `json:"favorite_count"`
	RatingScore   int64 `json:"rating_score"`
	RatingCount   int64 `json:"rating_count"`
	ViewCount     int64 `json:"view_count"`
	CommentCount  int64 `json:"comment_count"`
}

func New(cfg config.TypesenseConfig) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Client{config: cfg, http: &http.Client{
		Timeout: timeout,
		// The configured endpoint is the boundary for the Typesense API key.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (client *Client) Enabled() bool {
	return client != nil && client.config.Enabled
}

func (client *Client) Ready() bool {
	if !client.Enabled() || !client.ready.Load() {
		return false
	}
	until := client.readerUntil.Load()
	return until == 0 || time.Now().UnixNano() < until
}

func (client *Client) SetReady(ready bool) {
	if client != nil {
		client.ready.Store(ready)
	}
}

func (client *Client) Alias(kind string) string {
	return strings.TrimSpace(client.config.CollectionPrefix) + "_" + kind
}

func (client *Client) VersionedCollection(kind string, schemaVersion int) (string, error) {
	var id [12]byte
	if _, err := io.ReadFull(rand.Reader, id[:]); err != nil {
		return "", err
	}
	return client.Alias(kind) + "_v" + strconv.Itoa(schemaVersion) + "_" + hex.EncodeToString(id[:]), nil
}

func (client *Client) Health(ctx context.Context) error {
	if !client.Enabled() {
		return ErrUnavailable
	}
	return client.request(ctx, http.MethodGet, "/health", nil, nil, nil)
}

func (client *Client) AliasTarget(ctx context.Context, alias string) (string, error) {
	var response struct {
		Collection string `json:"collection_name"`
	}
	err := client.request(ctx, http.MethodGet, "/aliases/"+url.PathEscape(alias), nil, nil, &response)
	if err == nil && response.Collection == "" {
		return "", errors.New("empty Typesense alias target")
	}
	return response.Collection, err
}

func (client *Client) CreateCollection(ctx context.Context, schema CollectionSchema) error {
	return client.request(ctx, http.MethodPost, "/collections", nil, schema, nil)
}

func (client *Client) matchesSchema(ctx context.Context, name string, want CollectionSchema) (bool, error) {
	var got CollectionSchema
	err := client.request(ctx, http.MethodGet, "/collections/"+url.PathEscape(name), nil, nil, &got)
	if isStatus(err, 404) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if got.Name != name || got.DefaultSortingField != want.DefaultSortingField {
		return false, nil
	}
	fields := map[string]Field{}
	for _, f := range got.Fields {
		if _, exists := fields[f.Name]; exists {
			return false, nil
		}
		fields[f.Name] = f
	}
	indexed := func(f Field) bool { return f.Index == nil || *f.Index }
	sortable := func(f Field) bool {
		if f.Sort != nil {
			return *f.Sort
		}
		switch f.Type {
		case "int32", "int64", "float", "bool":
			return indexed(f)
		}
		return false
	}
	for _, w := range want.Fields {
		g, ok := fields[w.Name]
		delete(fields, w.Name)
		if !ok || g.Type != w.Type || g.Facet != w.Facet || g.Optional != w.Optional || g.Infix != w.Infix || indexed(g) != indexed(w) || sortable(g) != sortable(w) {
			return false, nil
		}
	}
	for name, extra := range fields {
		if name != "id" && !extra.Optional {
			return false, nil
		}
	}
	return true, nil
}

func (client *Client) DeleteCollection(ctx context.Context, collection string) error {
	err := client.request(ctx, http.MethodDelete, "/collections/"+url.PathEscape(collection), nil, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (client *Client) UpsertAlias(ctx context.Context, alias, collection string) error {
	return client.request(ctx, http.MethodPut, "/aliases/"+url.PathEscape(alias), nil,
		map[string]string{"collection_name": collection}, nil)
}

func (client *Client) ImportDocuments(ctx context.Context, collection string, documents []map[string]any) error {
	_, results := client.importBatches(ctx, collection, documents)
	return errors.Join(results...)
}

type rejectedDocument struct {
	code   int
	reason string
}

func (e *rejectedDocument) Error() string {
	return fmt.Sprintf("typesense rejected a document (%d)", e.code)
}

func (e *rejectedDocument) permanent() bool {
	switch e.code {
	case 400, 409, 413, 422:
		return true
	}
	return false
}

// Encode each document once. The spans, wire body and progress counters
// include the same terminating newline and use the same HTML escaping.
func (c *Client) importBatches(ctx context.Context, collection string, docs []map[string]any) (int64, []error) {
	results := make([]error, len(docs))
	var encoded, batch bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	var total int64
	first := 0
	flush := func(end int) {
		if end == first {
			return
		}
		n := batch.Len()
		acks, err := c.importRows(ctx, collection, &batch, end-first)
		if err != nil {
			// A truncated or malformed response cannot safely be mapped by ordinal.
			for i := first; i < end; i++ {
				results[i] = err
			}
		} else {
			copy(results[first:end], acks)
			total += int64(n)
		}
		first = end
		batch.Reset()
	}
	for i, doc := range docs {
		encoded.Reset()
		err := encoder.Encode(doc)
		if err != nil || encoded.Len() > searchImportByteBudget {
			flush(i)
			if err == nil {
				err = &rejectedDocument{413, "search document exceeds import budget"}
			}
			results[i] = err
			first = i + 1
			continue
		}
		if batch.Len()+encoded.Len() > searchImportByteBudget {
			flush(i)
		}
		batch.Write(encoded.Bytes())
	}
	flush(len(docs))
	return total, results
}

func (c *Client) importRows(ctx context.Context, collection string, body io.Reader, count int) ([]error, error) {
	var raw json.RawMessage
	err := c.requestWithContentType(ctx, http.MethodPost, "/collections/"+url.PathEscape(collection)+"/documents/import",
		url.Values{"action": {"upsert"}}, "text/plain", body, &raw)
	if err != nil {
		if isStatus(err, 404) {
			c.SetReady(false)
		}
		return nil, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	results := make([]error, 0, count)
	for scanner.Scan() {
		var row struct {
			Success *bool  `json:"success"`
			Code    int    `json:"code"`
			Error   string `json:"error"`
		}
		if len(results) >= count || json.Unmarshal(scanner.Bytes(), &row) != nil || row.Success == nil {
			return nil, errors.New("invalid Typesense import receipt")
		}
		var rejection error
		if !*row.Success {
			rejection = &rejectedDocument{row.Code, "document_rejected"}
		}
		results = append(results, rejection)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(results) != count {
		return nil, fmt.Errorf("typesense acknowledged %d of %d documents", len(results), count)
	}
	return results, nil
}

func (client *Client) DeleteDocument(ctx context.Context, collection, documentID string) error {
	query := url.Values{"ignore_not_found": {"true"}}
	err := client.request(ctx, http.MethodDelete,
		"/collections/"+url.PathEscape(collection)+"/documents/"+url.PathEscape(documentID), query, nil, nil)
	// ignore_not_found already covers a missing document. A 404 is ambiguous.
	return err
}

func (client *Client) Search(ctx context.Context, request SearchRequest) (SearchResult, error) {
	if !client.Ready() || client.KindUnavailable(request.Collection) {
		return SearchResult{}, ErrUnavailable
	}
	page, perPage := max(1, request.Page), min(max(1, request.PerPage), 250)
	query := url.Values{
		"q":                {request.Query},
		"query_by":         {strings.Join(request.QueryBy, ",")},
		"page":             {strconv.Itoa(page)},
		"per_page":         {strconv.Itoa(perPage)},
		"prefix":           {"true"},
		"num_typos":        {"2"},
		"drop_tokens_mode": {"both_sides:3"},
	}
	fields := "internal_id"
	if request.Collection == "servers" {
		fields += ",created_at,updated_at,heat_sort_asc,heat_sort_desc,download_count,favorite_count,rating_score,rating_count,view_count,comment_count"
	}
	query.Set("include_fields", fields)
	query.Set("highlight_fields", "none")
	query.Set("enable_highlight_v1", "false")
	filter := "internal_id:>0"
	if request.FilterBy != "" {
		filter += " && (" + request.FilterBy + ")"
	}
	query.Set("filter_by", filter)
	if request.SortBy != "" {
		query.Set("sort_by", request.SortBy)
	}
	if len(request.FacetBy) > 0 {
		query.Set("facet_by", strings.Join(request.FacetBy, ","))
	}
	if len(request.Infix) > 0 {
		query.Set("infix", strings.Join(request.Infix, ","))
	}
	var response struct {
		Found *int `json:"found"`
		Hits  []struct {
			Document SearchHit `json:"document"`
		} `json:"hits"`
		FacetCounts []struct {
			FieldName string `json:"field_name"`
			Counts    []struct {
				Name  string `json:"value"`
				Count int    `json:"count"`
			} `json:"counts"`
		} `json:"facet_counts"`
	}
	err := client.request(ctx, http.MethodGet,
		"/collections/"+url.PathEscape(client.Alias(request.Collection))+"/documents/search", query, nil, &response)
	if err != nil {
		if errors.Is(err, ErrUnavailable) || isStatus(err, http.StatusNotFound) {
			client.SetReady(false)
		}
		return SearchResult{}, err
	}
	if response.Found == nil || *response.Found < 0 || response.Hits == nil || len(response.Hits) > *response.Found {
		return SearchResult{}, errors.New("incomplete Typesense search response")
	}
	result := SearchResult{
		Found: *response.Found, IDs: make([]int64, 0, len(response.Hits)),
		Hits: make([]SearchHit, 0, len(response.Hits)), Facets: make(map[string]map[string]int),
	}
	for _, hit := range response.Hits {
		if hit.Document.InternalID <= 0 {
			return SearchResult{}, errors.New("missing Typesense candidate ID")
		}
		result.IDs = append(result.IDs, hit.Document.InternalID)
		result.Hits = append(result.Hits, hit.Document)
	}
	for _, facet := range response.FacetCounts {
		values := make(map[string]int, len(facet.Counts))
		for _, count := range facet.Counts {
			values[count.Name] = count.Count
		}
		result.Facets[facet.FieldName] = values
	}
	return result, nil
}

type statusError struct {
	Status int
	Body   string
}

func (err *statusError) Error() string {
	return fmt.Sprintf("Typesense returned HTTP %d", err.Status)
}

func isStatus(err error, status int) bool {
	var responseError *statusError
	return errors.As(err, &responseError) && responseError.Status == status
}

func (client *Client) request(ctx context.Context, method, path string, query url.Values, input any, output any) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	return client.requestWithContentType(ctx, method, path, query, "application/json", body, output)
}

func (client *Client) requestWithContentType(ctx context.Context, method, path string, query url.Values, contentType string, body io.Reader, output any) error {
	if !client.Enabled() {
		return ErrUnavailable
	}
	target := strings.TrimRight(client.config.URL, "/") + "/" + strings.TrimLeft(path, "/")
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	request.Header.Set("X-TYPESENSE-API-KEY", client.config.APIKey)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "mcmods-cn-backend/search-index")
	if body != nil {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := client.http.Do(request)
	if err != nil {
		// Canceling one request does not change the health of the shared provider.
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		client.SetReady(false)
		return ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		client.SetReady(false)
		return fmt.Errorf("%w: Typesense returned an unexpected HTTP %d response", ErrUnavailable, response.StatusCode)
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
	if readErr != nil {
		return readErr
	}
	if len(raw) > 8<<20 {
		return errors.New("Typesense response exceeds 8 MiB")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		responseError := &statusError{Status: response.StatusCode}
		if response.StatusCode >= http.StatusInternalServerError {
			client.SetReady(false)
			return fmt.Errorf("%w: %w", ErrUnavailable, responseError)
		}
		return responseError
	}
	if output != nil && len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("empty Typesense response")
	}
	if output == nil {
		return nil
	}
	if targetRaw, ok := output.(*json.RawMessage); ok {
		*targetRaw = append((*targetRaw)[:0], raw...)
		return nil
	}
	if err := json.Unmarshal(raw, output); err != nil {
		return fmt.Errorf("decode Typesense response: %w", err)
	}
	return nil
}
