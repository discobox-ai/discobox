package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// What the agent keeps of its rex (ADR 26-12-12-338 §1): the session it made,
// and each exec's latest run in it.

const rexSessionKey = "rex_session"

// RexSession is the ID of the rex session the agent created, or empty.
func (s *Store) RexSession(ctx context.Context) (string, error) {
	var state AgentState
	err := s.read.WithContext(ctx).Where("key = ?", rexSessionKey).Take(&state).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	return state.Value, err
}

// SetRexSession keeps the ID of the rex session the agent created.
func (s *Store) SetRexSession(ctx context.Context, id string) error {
	return s.write.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).
		Create(&AgentState{Key: rexSessionKey, Value: id}).Error
}

// SaveRexRun replaces the exec's run.
func (s *Store) SaveRexRun(ctx context.Context, run execs.RexRun) error {
	row := RexRun{
		ExecID: run.ExecID, Unit: run.Unit, BlockID: run.BlockID, Instance: run.Instance, Restores: run.Restores,
		Outcome: run.Outcome, UID: run.UID, GID: run.GID, Groups: run.Groups, Record: run.Record,
		HadRunner: run.HadRunner, RunnerStarted: run.RunnerStarted,
	}
	return s.write.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
}

// ListRexRuns is every exec's latest rex run.
func (s *Store) ListRexRuns(ctx context.Context) ([]execs.RexRun, error) {
	var rows []RexRun
	if err := s.read.WithContext(ctx).Order("exec_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]execs.RexRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, execs.RexRun{
			ExecID: row.ExecID, Unit: row.Unit, BlockID: row.BlockID, Instance: row.Instance, Restores: row.Restores,
			Outcome: row.Outcome, UID: row.UID, GID: row.GID, Groups: row.Groups, Record: row.Record,
			HadRunner: row.HadRunner, RunnerStarted: row.RunnerStarted,
		})
	}
	return out, nil
}

// updateRexRun changes one column of the exec's run while it is unit's. It is
// one statement, since a keeper writes from its own process.
func (s *Store) updateRexRun(ctx context.Context, execID, unit, column string, value any) error {
	return s.write.WithContext(ctx).Model(&RexRun{}).
		Where("exec_id = ? AND unit = ?", execID, unit).
		Update(column, value).Error
}

// RecordRexEnd records what became of the run of unit.
func (s *Store) RecordRexEnd(ctx context.Context, execID, unit, outcome string) error {
	return s.updateRexRun(ctx, execID, unit, "outcome", outcome)
}

// SetRexRecord records what rex holds for the run of unit.
func (s *Store) SetRexRecord(ctx context.Context, execID, unit, record string) error {
	return s.updateRexRun(ctx, execID, unit, "record", record)
}

// SetRexRunnerStarted records that the run's runner started its harness.
func (s *Store) SetRexRunnerStarted(ctx context.Context, execID, unit string) error {
	return s.updateRexRun(ctx, execID, unit, "runner_started", true)
}

// DeleteRexRun forgets the exec's run.
func (s *Store) DeleteRexRun(ctx context.Context, execID string) error {
	return s.write.WithContext(ctx).Where("exec_id = ?", execID).Delete(&RexRun{}).Error
}

const rexHarnessKey = "rex_harness"

// RexHarness is the harness rex's saved state was made under, or empty.
func (s *Store) RexHarness(ctx context.Context) (string, error) {
	var state AgentState
	err := s.read.WithContext(ctx).Where("key = ?", rexHarnessKey).Take(&state).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	return state.Value, err
}

// SetRexHarness keeps the harness rex's saved state is made under.
func (s *Store) SetRexHarness(ctx context.Context, id string) error {
	return s.write.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).
		Create(&AgentState{Key: rexHarnessKey, Value: id}).Error
}
