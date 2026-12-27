package httpapi

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/security"
)

type seedProviderPoolKey struct{}

var seedIdentifier = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type seedTypeResult struct {
	Count       int        `json:"count"`
	Failure     string     `json:"failure,omitempty"`
	NextRetryAt *time.Time `json:"nextRetryAt,omitempty"`
}
type seedPreview struct {
	ExternalID  string   `json:"externalProjectId"`
	ProjectType string   `json:"projectType"`
	Status      string   `json:"status"`
	Source      string   `json:"source"`
	Missing     []string `json:"missingLocales"`
	UpperBound  int64    `json:"maxTokensPerLocale"`
	Remaining   int64    `json:"remainingTokens"`
	Blocker     string   `json:"blocker,omitempty"`
}
type seedDiscoveryReport struct {
	Preview []seedPreview
	Types   map[string]seedTypeResult
}

type seedPreviewInput struct {
	Status string
	Raw    []byte
	Done   []string
}

func (worker *SeedCrawlerWorker) previewInputs(ctx context.Context, hits []seedModrinthHit) (map[string]seedPreviewInput, error) {
	out := make(map[string]seedPreviewInput)
	for len(hits) > 0 {
		size := min(len(hits), 50)
		ids := make([]string, size)
		for i, hit := range hits[:size] {
			ids[i] = hit.ProjectID
		}
		hits = hits[size:]
		rows, err := worker.server.db.Query(ctx, `select c.external_project_id,c.status,coalesce(c.translation_source,d.payload),
 coalesce(l.locales,'{}') from seed_crawler_candidates c left join user_drafts d on d.public_id=c.bound_draft_id
 left join lateral(select array_agg(locale order by locale) locales from seed_crawler_translation_tasks
 where candidate_id=c.id and status='completed') l on true where c.external_project_id=any($1::text[])`, ids)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k string
			var v seedPreviewInput
			if err = rows.Scan(&k, &v.Status, &v.Raw, &v.Done); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = v
		}
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (worker *SeedCrawlerWorker) previewSeed(input seedPreviewInput, hit seedModrinthHit, kind string, ai aiConfigPayload, binding aiTaskModelConfig, targets []string, balance int64, enabled bool) (seedPreview, error) {
	p := seedPreview{ExternalID: hit.ProjectID, ProjectType: kind, Remaining: balance, Missing: []string{}, Source: "search", Status: "new"}
	var err error
	if input.Status != "" {
		p.Status = input.Status
	}
	raw, done := input.Raw, input.Done
	// Search only supplies English summary metadata. A full import can be
	// larger, so report the model bound until a source is actually pinned.
	present := map[string]bool{"en-US": true}
	var sourceLocale string
	var items []map[string]string
	if len(raw) > 0 {
		p.Source = "snapshot"
		sourceLocale, items, err = seedDraftTranslationSource(raw)
		if err != nil {
			return p, err
		}
		present = map[string]bool{sourceLocale: true}
		var draft struct {
			Localizations []seedDraftLocalizationSource `json:"localizations"`
		}
		if err = json.Unmarshal(raw, &draft); err != nil {
			return p, err
		}
		for _, l := range draft.Localizations {
			if strings.TrimSpace(l.Name) != "" {
				present[normalizeContentLocale(l.Locale)] = true
			}
		}
	}
	for _, tag := range done {
		present[tag] = true
	}
	_, model, ok := resolveAIModel(ai, binding.ModelKey)
	if !enabled {
		p.Blocker = "paid_disabled"
	} else if !ok {
		p.Blocker = "unbound"
	} else if balance <= 0 {
		p.Blocker = "quota"
	}
	for _, locale := range targets {
		if present[locale] {
			continue
		}
		p.Missing = append(p.Missing, locale)
		if !ok {
			continue
		}
		amount := min(int64(model.ContextTokens), int64(maxAITranslationPromptBytes)+aiTranslationRequestOverheadTokens+int64(min(model.MaxOutputTokens, maxAITranslationOutputTokens)))
		if len(raw) > 0 {
			payload := map[string]any{"sourceLocale": sourceLocale, "targetLocale": locale, "items": items}
			freezeTranslationGlossary(payload, ai.Translation.Glossary)
			encoded, _ := json.Marshal(payload)
			bound, e := aiTranslationReservationForPayload(aiTaskContentTranslation, binding, model, encoded)
			if e != nil {
				p.Blocker = "context"
			} else {
				amount = bound
			}
		}
		p.UpperBound = max(amount, p.UpperBound)
	}
	if p.UpperBound > balance && p.Blocker == "" {
		p.Blocker = "quota"
	}
	return p, nil
}

func (worker *SeedCrawlerWorker) saveSeedReport(ctx context.Context, id int64, report seedDiscoveryReport) error {
	return worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update seed_crawler_runs set preview=$2,type_results=$3 where id=$1`, id, report.Preview, report.Types)
		return err
	})
}

const seedNextLanguageSQL = `coalesce((select min(case
 when status in ('failed','running') and paid_attempt=attempts and paid_attempt>0 then 'infinity'::timestamptz
 when failure_kind='quota' then (current_date+1)::timestamptz
 else greatest(retry_at,now()+interval '30 seconds') end)
 from seed_crawler_translation_tasks t where t.candidate_id=$1 and t.status<>'completed' and t.locale=any((select target_locales from seed_crawler_configs where id)::text[])),now()+interval '5 minutes')`

func (worker *SeedCrawlerWorker) recoverSeedSubmissions(ctx context.Context, actor security.Claims, cfg seedCrawlerRuntimeConfig, stats map[string]int) error {
	type saved struct {
		ID       int64
		Kind     string
		External string
		Hit      seedModrinthHit
	}
	var tasks []saved
	err := worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `with due as (select id from seed_crawler_candidates c
 where drafted_at is not null and translation_source is null and status in ('submitting','failed','draft_unavailable')
 and project_type=any($1) and submission_retry_at<=now()
 and not exists(select from seed_crawler_runs r where r.id=c.processing_run_id and r.lease_owner=c.processing_owner and r.status='running' and r.lease_expires_at>now())
 and (status<>'draft_unavailable' or
 exists(select from user_drafts where public_id=c.bound_draft_id and user_id=$3 and submitted_at is null and expires_at>now())
 or exists(select from project_external_sources where source_type='modrinth' and external_project_id=c.external_project_id)
 or exists(select from mods where c.project_type='mod' and modrinth_project_id=c.external_project_id)
 or exists(select from simple_projects where project_type=c.project_type and modrinth_project_id=c.external_project_id))
 order by submission_retry_at,id limit $2 for update skip locked)
 update seed_crawler_candidates c set submission_retry_at=now()+interval '15 minutes'
 from due where due.id=c.id returning c.id,c.project_type,c.external_project_id,c.payload`, cfg.ProjectTypes, cfg.BatchSize, actor.Subject)
		if err != nil {
			return err
		}
		tasks, err = pgx.CollectRows(rows, pgx.RowToStructByPos[saved])
		return err
	})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		hit := task.Hit
		hit.ProjectID = task.External
		if !seedIdentifier.MatchString(hit.Slug) {
			hit.Slug = task.External
		}
		status, e := worker.resumeSeedDraft(ctx, task.ID, actor, task.Kind, hit, cfg.AutoSubmitReview)
		if errors.Is(e, errSeedCrawlerLeaseOwnershipLost) {
			return e
		}
		if e != nil {
			stats["failed"]++
		} else {
			switch status {
			case "draft":
				stats["drafts"]++
			case "submitted":
				stats["submitted"]++
			case "draft_unavailable":
				stats["unavailableDrafts"]++
			case "duplicates":
				stats["duplicates"]++
			}
		}
		if err = worker.withOwnedRun(ctx, func(tx pgx.Tx) error {
			if e != nil {
				_, err := tx.Exec(ctx, `update seed_crawler_candidates set status='failed',last_error=$2,submission_retry_at=now()+interval '5 minutes',updated_at=now() where id=$1 and status in ('failed','submitting')`, task.ID, truncateRunes(e.Error(), 1000))
				return err
			}
			_, err := tx.Exec(ctx, `update seed_crawler_candidates set submission_retry_at=now() where id=$1`, task.ID)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func providerRetryDelay(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		return time.Duration(min(seconds, 3600)) * time.Second
	}
	if date, err := http.ParseTime(raw); err == nil {
		return max(0, min(date.Sub(now), time.Hour))
	}
	return 0
}

func seedFailureResult(err error) seedTypeResult {
	kind := "upstream"
	delay := time.Minute
	var status *providerHTTPStatusError
	if errors.As(err, &status) {
		kind = "http_" + strconv.Itoa(status.statusCode)
		if status.message == "upstream cooldown" {
			kind = "local_cooldown"
		}
		delay = max(delay, status.retryAfter)
	} else if errors.Is(err, errProviderCoolingDown) {
		kind = "local_cooldown"
	} else if errors.Is(err, context.DeadlineExceeded) {
		kind = "timeout"
	}
	at := time.Now().UTC().Add(delay + rand.N(15*time.Second))
	return seedTypeResult{Failure: kind, NextRetryAt: &at}
}

// Cache counts only. Credentials participate in the digest and never appear in
// keys or error receipts. A short lease coalesces concurrent probes across pods.
func seedSearchProbe(ctx context.Context, db *pgxpool.Pool, client *http.Client, cfg modImportConfig, kind string, h http.Header) (seedModrinthSearchResponse, error) {
	var probe seedModrinthSearchResponse
	key := projectFileProviderCacheKey("modrinth", "seed-count", kind, cfg)
	// A successor can take over only after expiry, so each returned deadline
	// is a strictly increasing claim generation. Bound slot wait plus HTTP.
	lease := 2*max(client.Timeout, time.Second) + 10*time.Second
	var generation time.Time
	if db != nil {
		for {
			var total int
			err := db.QueryRow(ctx, `insert into seed_probe_cache(cache_key,total,valid_until) values($1,-1,clock_timestamp()+$2::interval)
 on conflict(cache_key) do update set total=-1,valid_until=excluded.valid_until where seed_probe_cache.valid_until<=clock_timestamp() returning valid_until`, key, lease.String()).Scan(&generation)
			if err == nil {
				break
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return probe, err
			}
			err = db.QueryRow(ctx, `select total from seed_probe_cache where cache_key=$1`, key).Scan(&total)
			if err == nil && total >= 0 {
				probe.TotalHits = total
				return probe, nil
			}
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return probe, err
			}
			select {
			case <-ctx.Done():
				return probe, ctx.Err()
			case <-time.After(100*time.Millisecond + rand.N(100*time.Millisecond)):
			}
		}
	}
	probeCtx, stop := context.WithTimeout(ctx, lease-3*time.Second)
	defer stop()
	err := seedSearchPage(probeCtx, db, client, cfg, kind, 1, 0, h, &probe)
	if db != nil {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var save error
		if err != nil {
			_, save = db.Exec(finish, `delete from seed_probe_cache where cache_key=$1 and total=-1 and valid_until=$2`, key, generation)
		} else {
			_, save = db.Exec(finish, `update seed_probe_cache set total=$2,valid_until=now()+interval '20 seconds' where cache_key=$1 and total=-1 and valid_until=$3`, key, max(0, probe.TotalHits), generation)
		}
		err = errors.Join(err, save)
	}
	return probe, err
}

func seedSearchPage(ctx context.Context, db *pgxpool.Pool, client *http.Client, cfg modImportConfig, kind string, limit, offset int, h http.Header, response *seedModrinthSearchResponse) (err error) {
	if db != nil {
		release, e := claimSeedProvider(ctx, db, cfg.Modrinth.BaseURL, client.Timeout)
		if e != nil {
			return e
		}
		defer func() { err = errors.Join(err, release(err)) }()
	}
	return getProviderJSON(ctx, client, seedModrinthSearchURL(cfg.Modrinth.BaseURL, kind, limit, offset), h, response)
}

// Throttle each origin across replicas without holding a transaction during
// HTTP or a sleep. Slot leases survive worker crashes only for a request timeout.
func claimSeedProvider(ctx context.Context, db *pgxpool.Pool, base string, timeout time.Duration) (func(error) error, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid seed upstream")
	}
	origin := strings.ToLower(u.Host)
	owner := cryptorand.Text()
	for {
		var slot int
		var delay float64
		var cooldown float64
		err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if _, e := tx.Exec(ctx, `insert into seed_provider_throttle(origin) values($1) on conflict do nothing`, origin); e != nil {
				return e
			}
			if e := tx.QueryRow(ctx, `select extract(epoch from (next_at-clock_timestamp()))::float8,extract(epoch from (cooldown_until-clock_timestamp()))::float8 from seed_provider_throttle where origin=$1 for update`, origin).Scan(&delay, &cooldown); e != nil {
				return e
			}
			if delay > 0 || cooldown > 0 {
				return nil
			}
			if _, e := tx.Exec(ctx, `insert into seed_provider_slots(origin,slot,available_at) select $1,i,now() from generate_series(1,2) i on conflict do nothing`, origin); e != nil {
				return e
			}
			e := tx.QueryRow(ctx, `update seed_provider_slots set owner=$2,available_at=clock_timestamp()+$3::interval where origin=$1 and slot=(
 select slot from seed_provider_slots where origin=$1 and available_at<=clock_timestamp() order by slot limit 1 for update skip locked) returning slot`, origin, owner, (timeout + 5*time.Second).String()).Scan(&slot)
			if errors.Is(e, pgx.ErrNoRows) {
				delay = 0.15
				return nil
			}
			if e != nil {
				return e
			}
			_, e = tx.Exec(ctx, `update seed_provider_throttle set next_at=clock_timestamp()+interval '80 milliseconds' where origin=$1`, origin)
			return e
		})
		if err != nil {
			return nil, err
		}
		if cooldown > 0 {
			return nil, &providerHTTPStatusError{statusCode: 429, message: "upstream cooldown", retryAfter: time.Duration(cooldown * float64(time.Second))}
		}
		if slot != 0 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(delay*float64(time.Second)) + rand.N(50*time.Millisecond)):
		}
	}
	return func(failure error) error {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var status *providerHTTPStatusError
		var hold time.Duration
		if errors.As(failure, &status) && (status.statusCode == 429 || status.retryAfter > 0) {
			hold = max(time.Second, status.retryAfter) + rand.N(time.Second)
		}
		_, err := db.Exec(finish, `with released as (update seed_provider_slots set available_at=now(),owner='' where origin=$1 and owner=$2)
 update seed_provider_throttle set cooldown_until=greatest(cooldown_until,clock_timestamp()+$3::interval) where origin=$1 and $3::interval>interval '0'`, origin, owner, hold.String())
		return err
	}, nil
}
