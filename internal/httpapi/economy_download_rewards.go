package httpapi

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// Preserve the original ownership, step and currency policy within the caller's
// transaction; capability disclosure, activity and rewards share one outcome.
func (s *Server) recordOwnedContentDownloadTx(ctx context.Context, tx pgx.Tx, objectType, objectPublicID string, ownerID, downloaderID int64) error {
	if ownerID <= 0 || ownerID == downloaderID {
		return nil
	}
	config, err := loadEconomyRewardConfigTx(ctx, tx)
	if err != nil {
		return err
	}
	// The counter measures committed ticket intents, not bytes transferred.
	// The first ticket under each policy starts at one, even after a pause.
	versions := map[string]string{}
	codes := []string{}
	byCode := map[string]economyDownloadReward{}
	for _, rule := range config.DownloadRewards {
		if rule.ObjectType == objectType {
			codes = append(codes, rule.Currency)
			byCode[rule.Currency] = rule
			versions[rule.Currency] = strconv.FormatInt(rule.Version, 10)
		}
	}
	var objectRouteID, downloads int64
	var bases map[string]int64
	err = tx.QueryRow(ctx, `insert into content_download_counters as c(object_route_id,owner_id,downloads,last_download_at,reward_baselines)
 select id,$3,1,now(),(select coalesce(jsonb_object_agg(value,0),'{}') from jsonb_each_text($4::jsonb))
 from public_routes where entity_type=$1 and public_id=$2
 on conflict(object_route_id,owner_id) do update set downloads=c.downloads+1,last_download_at=now(),
 reward_baselines=(select coalesce(jsonb_object_agg(value,coalesce((c.reward_baselines->>value)::bigint,c.downloads)),'{}')
 from jsonb_each_text($4::jsonb))
 returning object_route_id,downloads,reward_baselines`, objectType, objectPublicID, ownerID, versions).Scan(&objectRouteID, &downloads, &bases)
	if err != nil {
		return err
	}
	due := []string{}
	for _, code := range codes {
		if (downloads-bases[versions[code]])%byCode[code].DownloadsPerReward == 0 {
			due = append(due, code)
		}
	}
	if len(due) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `insert into content_download_reward_counters as c(object_route_id,owner_id,currency_id,rewarded_steps)
 select $1,$2,id,1 from currencies where status='active' and code=any($3) order by code for share
 on conflict(object_route_id,owner_id,currency_id) do update set rewarded_steps=c.rewarded_steps+1,updated_at=now()
 returning currency_id,(select code from currencies where id=c.currency_id)`, objectRouteID, ownerID, due)
	if err != nil {
		return err
	}
	coins, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID   int64
		Code string
	}])
	if err != nil {
		return err
	}
	if len(coins) != len(due) {
		return errInactiveEconomyCurrency
	}
	for _, coin := range coins {
		rule := byCode[coin.Code]
		_, err = tx.Exec(ctx, `select credit_currency_reward($1,$2,$3,'content_download_reward',$4,$5,$6,null,
 jsonb_build_object('downloads',$7::bigint,'steps',1,'ruleVersion',$8::bigint))`,
			ownerID, coin.ID, rule.Amount, objectType, objectPublicID, fmt.Sprintf("%d:%d", objectRouteID, downloads), downloads, rule.Version)
		if err != nil {
			return err
		}
	}
	return nil
}

// Only a changed or newly enabled rule starts a new earning period.
func assignDownloadVersions(ctx context.Context, tx pgx.Tx, payload *economyConfigPayload) error {
	old, err := loadEconomyConfig(ctx, tx)
	if err != nil {
		return err
	}
	for i := range payload.DownloadRewards {
		rule := &payload.DownloadRewards[i]
		rule.Version = 0
		for _, prev := range old.DownloadRewards {
			if prev.Currency == rule.Currency && prev.ObjectType == rule.ObjectType && prev.Amount == rule.Amount && prev.DownloadsPerReward == rule.DownloadsPerReward {
				rule.Version = prev.Version
				break
			}
		}
		if rule.Version == 0 {
			if err = tx.QueryRow(ctx, `select nextval('download_rule_version')`).Scan(&rule.Version); err != nil {
				return err
			}
		}
	}
	return nil
}
