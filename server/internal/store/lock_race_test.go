package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/store/lockrace"
)

// racedStore holds sandbox-1, which runs on pool-1 with config-1.
func racedStore(t *testing.T, dsn string) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, _ := lockrace.Open(t, dsn)
	config := &model.HarnessConfig{ID: "config-1", ProjectID: "project-1", Slug: "shell", Name: "Shell"}
	if err := s.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", HarnessConfigID: &config.ID, CreatedByUserID: "user-1", Name: "alpha"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: time.Now().UTC(),
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}},
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func isNotFound(err error) bool { return errors.Is(err, store.ErrNotFound) }

func deleteSandbox(s *store.Store) lockrace.Operation {
	return lockrace.Operation{Name: "delete", MayFail: isNotFound, Do: func(ctx context.Context) error {
		return s.DeleteSandbox(ctx, "project-1", "sandbox-1")
	}}
}

func renamePool(s *store.Store) lockrace.Operation {
	return lockrace.Operation{Name: "pool rename", Do: func(ctx context.Context) error {
		pool, err := s.GetPool(ctx, "project-1", "pool-1")
		if err != nil {
			return err
		}
		pool.Name = "Renamed"
		return s.UpdatePool(ctx, pool)
	}}
}

func renameHarnessConfig(s *store.Store) lockrace.Operation {
	return lockrace.Operation{Name: "harness config rename", Do: func(ctx context.Context) error {
		config, err := s.GetHarnessConfig(ctx, "project-1", "config-1")
		if err != nil {
			return err
		}
		config.Name = "Renamed"
		return s.UpdateHarnessConfig(ctx, config)
	}}
}

// The reports that record an event race the delete of their sandbox, the
// renames of its pool and its harness config, and the pass that moves and
// merges reports. While an older server keeps a sandbox's reports in its row,
// only the delete is raced: a report writes the row twice then, which can still
// deadlock with a rename until that server stops (ADR 27-01-01-848 §6), and
// the pass does nothing.
func TestRaceReportsThatRecordAnEvent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	settle := func(s *store.Store) lockrace.Operation {
		return lockrace.Operation{Name: "the pass over reports", Do: func(ctx context.Context) error { return s.SettleSandboxReports(ctx) }}
	}
	for name, report := range map[string]func(context.Context, *store.Store) error{
		"agent status": func(ctx context.Context, s *store.Store) error {
			return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
				ProjectID: "project-1", SandboxID: "sandbox-1", Status: agentStatusWithProgram("working", "", ""), ObservedAt: now, ProbeAt: now,
				Meta: &sandboxmeta.Meta{Name: "Reported"},
			})
		},
		"state": func(ctx context.Context, s *store.Store) error {
			batch := store.SandboxStateReportBatch{
				PoolID: "pool-1", BootID: "boot-1", Sequence: 2, ReportedAt: now, Complete: true,
				Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
			}
			for {
				_, err := s.ApplySandboxStateReports(ctx, batch)
				if !errors.Is(err, store.ErrSandboxReportsMoved) {
					return err
				}
			}
		},
	} {
		for _, race := range []struct {
			other func(*store.Store) lockrace.Operation
			older bool
		}{{deleteSandbox, false}, {renamePool, false}, {renameHarnessConfig, false}, {settle, false}, {deleteSandbox, true}} {
			name := name + " and " + race.other(nil).Name
			if race.older {
				name += " beside an older server"
			}
			t.Run(name, func(t *testing.T) {
				lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
					s := racedStore(t, dsn)
					if !race.older {
						// An older server that was back left a report for the
						// pass to merge.
						inTx(t, s, func(tx *gorm.DB) error {
							return tx.Model(&model.SandboxReportColumns{}).Where("id = ?", "sandbox-1").
								UpdateColumns(map[string]any{"agent_status": model.RawJSON(`{}`), "agent_status_observed_at": now.Add(-time.Minute)}).Error
						})
					} else {
						unmove(t, s, "sandbox-1", map[string]any{"agent_status": model.RawJSON(`{}`), "state_report_boot": "boot-1", "state_report_seq": 1})
						olderServer(t, s)
						if err := s.SetOlderServers(context.Background(), true); err != nil {
							t.Fatal(err)
						}
					}
					return lockrace.Race{Store: s, A: lockrace.Operation{Name: name + " report", MayFail: isNotFound, Do: func(ctx context.Context) error {
						return report(ctx, s)
					}}, B: race.other(s)}
				})
			})
		}
	}
}

// A report of a sandbox whose reports are still in its row moves them, once no
// older server is live. It races the delete of the sandbox, and a write of it.
func TestRaceAMoveOfReports(t *testing.T) {
	write := func(s *store.Store) lockrace.Operation {
		return lockrace.Operation{Name: "sandbox write", Do: func(ctx context.Context) error {
			sandbox, err := s.GetSandbox(ctx, "project-1", "sandbox-1")
			if err != nil {
				return err
			}
			sandbox.SetState(model.SandboxStateReady)
			return s.UpdateSandbox(ctx, sandbox)
		}}
	}
	for _, other := range []func(*store.Store) lockrace.Operation{deleteSandbox, write} {
		t.Run(other(nil).Name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				s := racedStore(t, dsn)
				unmove(t, s, "sandbox-1", map[string]any{"agent_status": model.RawJSON(`{}`)})
				return lockrace.Race{Store: s, A: lockrace.Operation{Name: "report that moves", MayFail: isNotFound, Do: func(ctx context.Context) error {
					return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
						ProjectID: "project-1", SandboxID: "sandbox-1", Status: agentStatusWithProgram("working", "", ""), ObservedAt: time.Now(),
					})
				}}, B: other(s)}
			})
		})
	}
}

// A create or a harness config change that races a rename ends with a latest
// event that has the new name.
func TestRaceARenameAgainstASandboxThatJoins(t *testing.T) {
	create := func(s *store.Store) lockrace.Operation {
		return lockrace.Operation{Name: "create", Do: func(ctx context.Context) error {
			config := "config-1"
			return s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-2", ProjectID: "project-1", PoolID: "pool-1", HarnessConfigID: &config, CreatedByUserID: "user-1", Name: "beta"})
		}}
	}
	for _, rename := range []func(*store.Store) lockrace.Operation{renamePool, renameHarnessConfig} {
		t.Run(rename(nil).Name, func(t *testing.T) {
			lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
				s := racedStore(t, dsn)
				return lockrace.Race{Store: s, A: create(s), B: rename(s), Check: func(t *testing.T) {
					for _, id := range []string{"sandbox-1", "sandbox-2"} {
						data := latestEventData(t, s)[id]
						if data.Pool == nil || data.HarnessConfig == nil || (data.Pool.Name != "Renamed" && data.HarnessConfig.Name != "Renamed") {
							t.Errorf("the latest event of %s names pool %+v and harness config %+v, want the new name", id, data.Pool, data.HarnessConfig)
						}
					}
				}}
			})
		})
	}
}

// A pool create takes the project's lock, so that what a holder of the lock
// read about the project's pools stays true until it commits.
func TestRaceAPoolCreateAgainstAProjectLock(t *testing.T) {
	lockrace.Run(t, func(t *testing.T, dsn string) lockrace.Race {
		s := racedStore(t, dsn)
		return lockrace.Race{Store: s,
			A: lockrace.Operation{Name: "pool create", Do: func(ctx context.Context) error {
				return s.CreatePool(ctx, &model.Pool{ID: "pool-2", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "second", ProviderInstanceID: "provider-1"}})
			}},
			B: lockrace.Operation{Name: "project lock", Do: func(ctx context.Context) error {
				return s.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
					if err := txStore.LockProject(ctx, "project-1"); err != nil {
						return err
					}
					var before, after int64
					if err := tx.Model(&model.Pool{}).Count(&before).Error; err != nil {
						return err
					}
					if err := tx.Model(&model.SandboxProviderInstance{}).Where("id = ?", "provider-1").Update("name", "renamed").Error; err != nil {
						return err
					}
					if err := tx.Model(&model.Pool{}).Count(&after).Error; err != nil {
						return err
					}
					if before != after {
						t.Errorf("the project had %d pools and then %d under its lock", before, after)
					}
					return nil
				})
			}},
		}
	})
}
