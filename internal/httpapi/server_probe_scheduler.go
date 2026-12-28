package httpapi

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/diagnostic"
	"mcmods-cn-backend/internal/lifecycle"
	"mcmods-cn-backend/internal/serverprobe"
)

const minecraftServerProbeInterval = 5 * time.Minute

// All scheduler invocations in this process share the probe budget. Database
// claims prevent duplicate work across instances; they do not limit concurrency.
var minecraftServerProbeSlots = make(chan struct{}, 32)

type minecraftServerProbeClaim struct {
	id          int64
	address     string
	nextProbeAt time.Time
}

// StartMinecraftServerProbeScheduler records one status sample every five
// minutes for approved servers. Work is claimed with SKIP LOCKED so multiple
// application instances do not probe the same server in the same interval.
func StartMinecraftServerProbeScheduler(ctx context.Context, db *pgxpool.Pool) {
	lifecycle.Go(ctx, func() {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		select {
		case <-lifecycle.Stopping(ctx):
			return
		case <-timer.C:
		}

		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		cycles := 0
		for {
			lifecycle.Run(ctx, func() { probeDueMinecraftServers(ctx, db) })
			cycles++
			if cycles%360 == 0 {
				lifecycle.Run(ctx, func() { cleanupMinecraftServerSamples(ctx, db) })
			}
			select {
			case <-lifecycle.Stopping(ctx):
				return
			case <-ticker.C:
			}
		}
	})
}

func probeDueMinecraftServers(ctx context.Context, db *pgxpool.Pool) {
	probeDueMinecraftServersWithProbe(ctx, db, serverprobe.Probe)
}

// Dependency injection stays private; production and owned integration tests
// share the same claim transaction, concurrency budget and persistence path.
func probeDueMinecraftServersWithProbe(ctx context.Context, db *pgxpool.Pool, probe minecraftServerProbeFunc) {
	var waitGroup sync.WaitGroup
	defer waitGroup.Wait()
	completed := make(chan struct{}, 1)
	batch := func(limit int) (count int) {
		reserved := limit
		defer func() {
			for range reserved {
				<-minecraftServerProbeSlots
			}
		}()
		if !lifecycle.CanClaim(ctx) {
			return
		}
		tx, err := db.Begin(ctx)
		if err != nil {
			log.Printf("begin Minecraft server probe claims: %v", err)
			return
		}
		defer tx.Rollback(ctx)
		rows, err := tx.Query(ctx, `with due as (
		select id,address from minecraft_servers
		where review_status='approved' and next_probe_at<=now()
		order by next_probe_at,id
		for update skip locked limit $1
	)
	update minecraft_servers server
	set next_probe_at=now()+interval '5 minutes'
	from due where server.id=due.id
	returning server.id,due.address,server.next_probe_at`, limit)
		if err != nil {
			log.Printf("claim Minecraft server probes: %v", err)
			return
		}
		claims := make([]minecraftServerProbeClaim, 0)
		for rows.Next() {
			var claim minecraftServerProbeClaim
			if err = rows.Scan(&claim.id, &claim.address, &claim.nextProbeAt); err != nil {
				rows.Close()
				log.Printf("read Minecraft server probe claims: %v", err)
				return
			}
			claims = append(claims, claim)
		}
		if err = finishRows(rows); err != nil {
			log.Printf("read Minecraft server probe claims: %v", err)
			return
		}
		if err = tx.Commit(ctx); err != nil {
			log.Printf("commit Minecraft server probe claims: %v", err)
			return
		}

		count = len(claims)
		for reserved > count {
			<-minecraftServerProbeSlots
			reserved--
		}
		for _, claim := range claims {
			reserved--
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				defer func() {
					select {
					case completed <- struct{}{}:
					default:
					}
				}()
				defer func() { <-minecraftServerProbeSlots }()
				if ctx.Err() != nil {
					return
				}
				var result serverprobe.Result
				probeErr := lifecycle.Protect(func() error { var err error; result, err = probe(ctx, claim.address); return err })
				if persistErr := persistMinecraftServerProbe(ctx, db, claim, result, probeErr); persistErr != nil {
					log.Printf("persist Minecraft server %d probe: %v", claim.id, persistErr)
				}
			}()
		}
		return
	}
	// Reserve before advancing next_probe_at. A stopped or saturated scheduler
	// leaves unclaimed rows due for another worker.
	end := time.Now().Add(8 * time.Second)
	const claimBudget = 2000
	for remaining := claimBudget; remaining > 0 && lifecycle.CanClaim(ctx) && time.Now().Before(end); {
		limit := 0
	reserve:
		for limit < remaining && len(minecraftServerProbeSlots) < lifecycle.ProbeBudget(ctx) {
			select {
			case minecraftServerProbeSlots <- struct{}{}:
				limit++
			default:
				break reserve
			}
		}
		if limit == 0 {
			// Only this invocation signals completed. With no claimed work a
			// saturated peer cannot wake us, so leave its rows due and return.
			if remaining == claimBudget {
				return
			}
			select {
			case <-completed:
				continue
			case <-time.After(time.Until(end)):
				return
			case <-lifecycle.Stopping(ctx):
				return
			}
		}
		count := batch(limit)
		remaining -= count
		if count < limit {
			return
		}
	}
}

func persistMinecraftServerProbe(ctx context.Context, db *pgxpool.Pool, claim minecraftServerProbeClaim, result serverprobe.Result, probeErr error) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// The scheduled time also identifies the claim. Only the current claim on
	// an approved server may publish samples and replace observed mod evidence.
	var serverID int64
	var previousIcon string
	err = tx.QueryRow(ctx, `select id,coalesce(icon_digest,'') from minecraft_servers
		where id=$1 and review_status='approved' and next_probe_at=$2 for update`,
		claim.id, claim.nextProbeAt).Scan(&serverID, &previousIcon)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if errors.Is(probeErr, serverprobe.ErrDestinationPolicy) {
		if _, err = tx.Exec(ctx, `update minecraft_servers set last_online=false,last_players_online=null,last_players_max=null,last_latency_ms=null,last_error='SERVER_DESTINATION_POLICY',last_checked_at=now() where id=$1`, serverID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if probeErr != nil {
		message := diagnostic.Text(probeErr.Error(), 2000)
		if _, err = tx.Exec(ctx, `insert into minecraft_server_status_samples(
			server_id,online,error
		) values($1,false,$2)`, serverID, message); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `update minecraft_servers set last_online=false,
			last_players_online=null,last_players_max=null,last_latency_ms=null,last_checked_at=now(),last_error=$2,mod_list_complete=false,loader='',detected_modded=false,modded=exists(select from minecraft_server_mods m join minecraft_server_mod_evidence e on e.server_mod_id=m.id where m.server_id=$1 and e.source='manual')
			where id=$1`, serverID, message); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	playersOnline, playersMax := result.PlayerSample()
	if _, err = tx.Exec(ctx, `insert into minecraft_server_status_samples(
		server_id,online,latency_ms,players_online,players_max,minecraft_version,protocol
	) values($1,true,$2,$3,$4,$5,$6)`, serverID, result.LatencyMS,
		playersOnline, playersMax, result.MinecraftVersion, result.Protocol); err != nil {
		return err
	}
	icon, err := bindServerIcon(ctx, tx, result.IconDataURI, previousIcon)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update minecraft_servers set
 last_online=true,last_latency_ms=$2,last_players_online=$3,last_players_max=$4,
		last_motd=$5,last_minecraft_version=$6,last_protocol=$7,last_checked_at=now(),
		last_error='',icon_digest=$8,detected_modded=$9,
 modded=$9 or exists(select from minecraft_server_mods m join minecraft_server_mod_evidence e on e.server_mod_id=m.id where m.server_id=$1 and e.source='manual'),
 loader=$10,mod_list_complete=$11,last_complete_at=case when $11 then now() else last_complete_at end
		where id=$1`, serverID, result.LatencyMS, playersOnline, playersMax,
		result.MOTD, result.MinecraftVersion, result.Protocol, icon,
		result.Modded || len(result.Mods) > 0, result.Loader, result.ModListComplete); err != nil {
		return err
	}
	if err = reconcileMinecraftServerProbeMods(ctx, tx, serverID, result.Mods, result.ModListComplete); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func cleanupMinecraftServerSamples(ctx context.Context, db *pgxpool.Pool) {
	settings, err := loadServerCatalogSettings(ctx, db)
	if err != nil {
		log.Printf("load Minecraft server sample retention settings: %v", err)
		return
	}
	cutoff := time.Now().Add(-time.Duration(settings.HistoryDays) * 24 * time.Hour)
	conn, err := db.Acquire(ctx)
	if err != nil {
		log.Printf("acquire sample retention connection: %v", err)
		return
	}
	defer conn.Release()
	var acquired bool
	if err = conn.QueryRow(ctx, `select pg_try_advisory_lock(hashtextextended('minecraft-server-retention',0))`).Scan(&acquired); err != nil {
		log.Printf("claim sample retention: %v", err)
		return
	}
	if !acquired {
		return
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, e := conn.Exec(release, `select pg_advisory_unlock(hashtextextended('minecraft-server-retention',0))`); e != nil {
			_ = conn.Hijack().Close(release)
		}
	}()
	for batch := 0; batch < 32; batch++ {
		tag, e := conn.Exec(ctx, `delete from minecraft_server_status_samples where id in
 (select id from minecraft_server_status_samples where checked_at<$1 order by checked_at,id limit 2000 for update skip locked)`, cutoff)
		if e != nil {
			log.Printf("cleanup Minecraft server samples: %v", e)
			return
		}
		if tag.RowsAffected() < 2000 {
			break
		}
		if batch == 31 {
			var oldest *time.Time
			if err = conn.QueryRow(ctx, `select min(checked_at) from minecraft_server_status_samples where checked_at<$1`, cutoff).Scan(&oldest); err != nil {
				log.Printf("check server sample retention backlog: %v", err)
			} else if oldest != nil {
				log.Printf("server sample retention backlog oldest=%s cutoff=%s", oldest.UTC().Format(time.RFC3339), cutoff.UTC().Format(time.RFC3339))
			}
		}
	}
	if _, err = conn.Exec(ctx, `delete from minecraft_server_icons where digest in(
 select i.digest from minecraft_server_icons i where not exists(select from minecraft_servers s where s.icon_digest=i.digest)
 order by i.digest limit 1000 for update of i skip locked)`); err != nil {
		log.Printf("cleanup server icons: %v", err)
	}
}
