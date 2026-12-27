package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/queue"
	"sync/atomic"
	"time"
)

type NATSInstance struct {
	ID          string     `json:"instanceId"`
	Role        string     `json:"role"`
	Desired     string     `json:"desiredRevision"`
	Applied     string     `json:"appliedRevision"`
	State       string     `json:"state"`
	Failure     string     `json:"failureCode"`
	Generation  uint64     `json:"generation"`
	Connected   bool       `json:"connected"`
	LastSuccess *time.Time `json:"lastSuccessAt"`
	Heartbeat   time.Time  `json:"heartbeatAt"`
}
type NATSFleet struct {
	Expected  int            `json:"expected"`
	Missing   int            `json:"missing"`
	Applied   int            `json:"applied"`
	Pending   int            `json:"pending"`
	Failed    int            `json:"failed"`
	Instances []NATSInstance `json:"instances"`
}

var natsHeartbeatFailures atomic.Uint64

func (s *Server) populateFleet(ctx context.Context, view *natsConfigResponse, heartbeatErr error) {
	fleet, err := s.natsFleet(ctx, view.Revision)
	view.Fleet = fleet
	view.FleetErrorCode = ""
	switch {
	case err != nil:
		view.FleetStatus = "unavailable"
		view.FleetErrorCode = "NATS_FLEET_UNAVAILABLE"
	case heartbeatErr != nil:
		view.FleetStatus = "degraded"
		view.FleetErrorCode = "NATS_HEARTBEAT_FAILED"
	default:
		view.FleetStatus = "available"
	}
}

func (s *Server) natsFleet(ctx context.Context, target string) (*NATSFleet, error) {
	rows, err := s.db.Query(ctx, `select instance_id,role,desired_revision,applied_revision,state,failure_code,generation,connected,last_success_at,heartbeat_at from nats_instances where heartbeat_at>now()-interval '30 seconds' order by instance_id`)
	if err != nil {
		return nil, err
	}
	members, err := pgx.CollectRows(rows, pgx.RowToStructByPos[NATSInstance])
	if err != nil {
		return nil, err
	}
	f := &NATSFleet{Expected: max(1, s.cfg.ReplicaCount), Instances: members}
	f.Missing = max(0, f.Expected-len(members))
	for _, m := range members {
		switch {
		case m.Failure != "":
			f.Failed++
		case m.Applied == target && m.State == "applied":
			f.Applied++
		default:
			f.Pending++
		}
	}
	return f, nil
}
func (s *Server) recordNATS(ctx context.Context, target, code string) error {
	if s.natsInstance == "" {
		return nil
	}
	status := s.queue.Status()
	state := "applied"
	if code != "" {
		state = "failed"
	} else if status.Recovering || s.natsApplied != target {
		state = "pending"
	}
	_, err := s.db.Exec(ctx, `insert into nats_instances(instance_id,role,desired_revision,applied_revision,state,failure_code,generation,connected,last_success_at)
 values($1,$2,$3,$4,$5,$6,$7,$8,case when $5='applied' then now() end)
 on conflict(instance_id) do update set desired_revision=$3,applied_revision=$4,state=$5,failure_code=$6,generation=$7,connected=$8,
 last_success_at=coalesce(excluded.last_success_at,nats_instances.last_success_at),heartbeat_at=now()`, s.natsInstance, s.cfg.Role, target, s.natsApplied, state, code, status.Generation, status.Connected)
	if err != nil {
		natsHeartbeatFailures.Add(1)
	}
	return err
}
func (s *Server) InitNATSInstance(id string, initial database.NATSConfigSetting) error {
	revision, err := natsConfigRevision(initial, s.cfg.SettingsEncryptionKey)
	if err != nil {
		return err
	}
	s.natsApplied = revision
	s.natsInstance = id
	return nil
}
func (s *Server) ReloadNATS(ctx context.Context) error {
	s.natsConfigMu.Lock()
	defer s.natsConfigMu.Unlock()
	read := func() (config.NATSConfig, string, error) {
		setting, err := database.ReadNATSConfig(ctx, s.db, s.cfg.NATS, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
		if err != nil {
			return config.NATSConfig{}, "", err
		}
		revision, err := natsConfigRevision(setting, s.cfg.SettingsEncryptionKey)
		if err == nil {
			err = s.cfg.ValidateNATSTransport(setting.Config)
		}
		return setting.Config, revision, err
	}
	next, revision, err := read()
	code := ""
	switch {
	case err != nil:
		code = "read_error"
	case revision != s.natsApplied:
		if err = s.queue.CheckTopology(next); err != nil {
			code = "migration_required"
			break
		}
		err = s.queue.ReconfigureWithPersistence(next, func(config.NATSConfig) error {
			_, latest, e := read()
			if e != nil {
				return e
			}
			if latest != revision {
				return errNATSConfigConflict
			}
			return ctx.Err()
		})
		if err == nil {
			s.natsApplied = revision
		} else if errors.Is(err, queue.ErrStreamDrift) {
			code = "stream_drift"
		} else {
			code = "candidate_failed"
		}
	}
	s.queue.FreezeDispatch(err != nil)
	if err == nil && s.cfg.Role == "worker" && !s.queue.Status().DeliveryReady {
		code = "delivery_unavailable"
		err = queue.ErrUnavailable
	}
	return errors.Join(err, s.recordNATS(ctx, revision, code))
}
