package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/diagnostic"
	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
)

const (
	projectUpdateNotificationBatchSize   = 200
	projectUpdateNotificationMaxAttempts = 8
)

type ProjectUpdateNotificationWorker struct {
	db    *pgxpool.Pool
	queue *queue.Client
	cache *querycache.Cache
	slots chan struct{}
}

func NewProjectUpdateNotificationWorker(db *pgxpool.Pool, queueClient *queue.Client, cache *querycache.Cache) *ProjectUpdateNotificationWorker {
	return &ProjectUpdateNotificationWorker{db: db, queue: queueClient, cache: cache, slots: make(chan struct{}, 4)}
}

func (worker *ProjectUpdateNotificationWorker) Start(ctx context.Context) error {
	if worker == nil || worker.db == nil {
		return errors.New("project update worker database is required")
	}
	subscribeErr := queue.ErrUnavailable
	if worker.queue != nil {
		subscribeErr = worker.queue.SubscribeTask(projectUpdateNotificationTaskCode, worker.handle)
	}
	lifecycle.Go(ctx, func() { worker.scan(ctx) })
	return subscribeErr
}

func (worker *ProjectUpdateNotificationWorker) scan(ctx context.Context) {
	lifecycle.Run(ctx, func() {
		if err := worker.processPending(ctx); err != nil {
			log.Printf("scan pending project update notifications: %v", err)
		}
	})
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-ticker.C:
			lifecycle.Run(ctx, func() {
				if err := worker.processPending(ctx); err != nil {
					log.Printf("scan pending project update notifications: %v", err)
				}
			})
		}
	}
}

func (worker *ProjectUpdateNotificationWorker) processPending(ctx context.Context) error {
	rows, err := worker.db.Query(ctx, `select event_id from project_update_notification_tasks
		where (status='pending' and next_attempt_at<=now()) or (status='processing' and updated_at<now()-interval '5 minutes')
		order by next_attempt_at,event_id limit 10`)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, 10)
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	for _, id := range ids {
		err = runDatabaseRecoveryTask(ctx, worker.queue, projectUpdateNotificationTaskCode, func(work context.Context) error {
			if runErr := worker.process(work, id); runErr != nil {
				if retryErr := worker.retry(ctx, id, runErr); retryErr != nil {
					return errors.Join(runErr, retryErr)
				}
			}
			return nil
		})
		if errors.Is(err, queue.ErrTaskDisabled) {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (worker *ProjectUpdateNotificationWorker) handle(ctx context.Context, raw []byte) error {
	var message projectUpdateTaskMessage
	if json.Unmarshal(raw, &message) != nil || message.EventID <= 0 {
		return errors.New("invalid project update task")
	}
	if err := worker.process(ctx, message.EventID); err != nil {
		return errors.Join(err, worker.retry(ctx, message.EventID, err))
	}
	return nil
}

type updateBatchError struct {
	error
	cursor, generation int64
}

func (e *updateBatchError) Unwrap() error { return e.error }
func (worker *ProjectUpdateNotificationWorker) process(ctx context.Context, eventID int64) (outErr error) {
	// One page per wake. Bound transport and recovery work together.
	if worker.slots != nil {
		select {
		case worker.slots <- struct{}{}:
			defer func() { <-worker.slots }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var routeID, actorID, nextUserID, generation int64
	var updateKind, projectName, projectURL string
	var sections []string
	// A concurrent batch may advance next_attempt_at after this transaction
	// starts. Recheck its due time using the live clock, including after a row
	// lock wait; transaction-stable now() would skip that immediately due batch.
	err = tx.QueryRow(ctx, `select event.project_route_id,coalesce(event.actor_user_id,0),event.update_kind,event.changed_sections,
		task.next_user_id,task.generation,route.canonical_path from project_update_notification_tasks task
		join project_update_events event on event.id=task.event_id
		join public_routes route on route.id=event.project_route_id
		where task.event_id=$1 and task.status in ('pending','processing') and task.next_attempt_at<=clock_timestamp()
		for update of task`, eventID).Scan(&routeID, &actorID, &updateKind, &sections, &nextUserID, &generation, &projectURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	cursor := nextUserID
	defer func() {
		if outErr != nil {
			outErr = &updateBatchError{outErr, cursor, generation}
		}
	}()
	if _, err = tx.Exec(ctx, `update project_update_notification_tasks set status='processing',updated_at=now() where event_id=$1`, eventID); err != nil {
		return err
	}
	projectName, err = publicProjectNameForUpdate(ctx, tx, routeID)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, `update project_update_notification_tasks set status='completed',updated_at=now(),last_error='target unavailable' where event_id=$1`, eventID)
		if err == nil {
			err = tx.Commit(ctx)
		}
		return err
	}
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `select follow.user_id,coalesce(nullif(account.preferred_ui_language,''),'zh-CN')
		from project_follows follow join users account on account.id=follow.user_id
		left join user_notification_settings settings on settings.user_id=follow.user_id
		where follow.project_route_id=$1 and follow.notifications_enabled and coalesce(settings.project_updates_enabled,true)
		and follow.user_id>$2 and follow.user_id<>$3 and account.status='active'
		order by follow.user_id limit $4`, routeID, nextUserID, actorID, projectUpdateNotificationBatchSize)
	if err != nil {
		return err
	}
	type recipient struct {
		id     int64
		locale string
	}
	recipients := make([]recipient, 0, projectUpdateNotificationBatchSize)
	for rows.Next() {
		var value recipient
		if err = rows.Scan(&value.id, &value.locale); err != nil {
			rows.Close()
			return err
		}
		recipients = append(recipients, value)
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	config, err := loadNotificationTemplateConfig(ctx, tx)
	if err != nil {
		return err
	}
	stableSections := uniqueProjectUpdateSections(sections)
	unknownSections := unknownProjectUpdateSections(stableSections)
	data, _ := json.Marshal(map[string]any{"url": projectURL, "projectUpdateEventId": eventID, "updateKind": updateKind, "changedSections": sections})
	insertedRecipients := make([]int64, 0, len(recipients))
	type group struct {
		rendered renderedNotificationTemplate
		ids      []int64
	}
	groups := map[string]*group{}
	resolved := map[string]*group{}
	for _, recipient := range recipients {
		g := resolved[recipient.locale]
		if g == nil {
			_, locale, _, err := selectNotificationTemplateForLocale(config, recipient.locale, "project_updated")
			if err != nil {
				return err
			}
			g = groups[locale]
			if g == nil {
				rendered, err := renderNotificationTemplateForLocale(config, locale, "project_updated", map[string]string{"project_name": projectName, "changed_sections": localizedProjectUpdateSectionText(locale, stableSections)})
				if err != nil {
					return err
				}
				g = &group{rendered: rendered}
				groups[locale] = g
			}
			resolved[recipient.locale] = g
		}
		g.ids = append(g.ids, recipient.id)
		nextUserID = recipient.id
	}
	for _, g := range groups {
		rendered := g.rendered
		params, err := json.Marshal(rendered.Values)
		if err != nil {
			return err
		}
		created, err := tx.Query(ctx, `insert into notifications(recipient_id,kind,title,body,source_locale,data,template_key,template_version,template_params,project_update_event_id)
          select recipient,'system',$2,$3,$4,$5::jsonb,$6,$7,$8::jsonb,$9 from unnest($1::bigint[]) recipient
          on conflict(recipient_id,project_update_event_id) where project_update_event_id is not null do nothing returning recipient_id`,
			g.ids, rendered.Title, rendered.Body, rendered.Locale, string(data), rendered.Key, rendered.Version, string(params), eventID)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(created, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		insertedRecipients = append(insertedRecipients, ids...)
	}
	if err = updateProjectUpdateNotificationProgress(ctx, tx, eventID, nextUserID, int64(len(insertedRecipients)),
		len(recipients) < projectUpdateNotificationBatchSize); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if len(unknownSections) > 0 && len(insertedRecipients) > 0 {
		fallbackCount := uint64(len(unknownSections)) * uint64(len(insertedRecipients))
		projectUpdateNotificationObservability.unknownSectionFallbacks.Add(fallbackCount)
		log.Printf("project update notification event %d used localized fallback for unknown sections %v (%d deliveries)", eventID, unknownSections, fallbackCount)
	}
	for _, userID := range insertedRecipients {
		if worker.cache != nil {
			worker.cache.InvalidateUnread(ctx, userID)
		}
		if worker.queue != nil {
			broadcastID, randomErr := secureHex(12)
			if randomErr != nil {
				continue
			}
			publishUserBroadcast(worker.queue, userID, realtimeEvent{ID: broadcastID, Type: "notification.created", Data: map[string]any{"kind": "system"}})
		}
	}
	return nil
}

func updateProjectUpdateNotificationProgress(ctx context.Context, tx pgx.Tx, eventID, nextUserID, insertedCount int64, completed bool) error {
	status := "pending"
	if completed {
		status = "completed"
	}
	_, err := tx.Exec(ctx, `update project_update_notification_tasks set status=$4,next_user_id=$2,attempt_count=0,generation=generation+1,
		notified_count=notified_count+$3,next_attempt_at=case when $4='pending' then now() else next_attempt_at end,
		last_error='',updated_at=now() where event_id=$1`, eventID, nextUserID, insertedCount, status)
	if err == nil && !completed {
		return wakeProjectUpdateTx(ctx, tx, eventID)
	}
	return err
}

func (worker *ProjectUpdateNotificationWorker) retry(ctx context.Context, eventID int64, cause error) error {
	var failed *updateBatchError
	if !errors.As(cause, &failed) {
		return cause
	} // No claim was acquired.
	detail := diagnostic.Text(cause.Error(), 1000)
	var attempts int
	var status string
	err := worker.db.QueryRow(ctx, `update project_update_notification_tasks set
		attempt_count=attempt_count+1,failure_count=failure_count+1,generation=generation+1,
		status=case when attempt_count+1>=$3 then 'failed' else 'pending' end,
		next_attempt_at=case when attempt_count+1>=$3 then next_attempt_at
			else now()+least(300,greatest(5,(attempt_count+1)*(attempt_count+1)*5))*interval '1 second' end,
		last_error=$2,updated_at=now()
		where event_id=$1 and status in ('pending','processing') and next_user_id=$4 and generation=$5
		returning attempt_count,status`, eventID, detail, projectUpdateNotificationMaxAttempts, failed.cursor, failed.generation).Scan(&attempts, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("persist project update notification retry: %w", err)
	}
	log.Printf("project update notification task %d attempt %d became %s: %v", eventID, attempts, status, cause)
	return nil
}

func publicProjectNameForUpdate(ctx context.Context, tx pgx.Tx, routeID int64) (string, error) {
	var name string
	err := tx.QueryRow(ctx, `select target.name from public_routes route `+visibleProjectJoin+` where route.id=$1 and target.name is not null`, routeID).Scan(&name)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("project name is empty")
	}
	return name, nil
}
