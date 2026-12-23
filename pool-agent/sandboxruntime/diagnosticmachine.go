package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
)

// describeRecord adds the machine record's flags and the driver calls of the
// sandbox's machine still abandoned, by this process or another.
func (r *MachineSandboxRuntime) describeRecord(sandboxID string, pool *sandboxdiagnostic.Pool) error {
	name, err := machineName(sandboxID)
	if err != nil {
		return err
	}
	if value, ok := r.abandoned.Load(name); ok {
		if call, ok := value.(*abandonedCall); ok {
			began := call.began.UTC()
			pool.AbandonedCalls = append(pool.AbandonedCalls, sandboxdiagnostic.AbandonedCall{Operation: call.op, Began: &began})
		}
	} else if note, ok := readAbandoned(r.abandonedMarkPath(name)); ok {
		pool.AbandonedCalls = append(pool.AbandonedCalls, sandboxdiagnostic.AbandonedCall{Operation: note.Operation, Began: &note.Began})
	}
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return fmt.Errorf("read the machine record: %w", err)
	}
	if ok {
		pool.GuestRepairNeeded, pool.RootLost, pool.Started, pool.Frozen = &record.GuestRepairNeeded, &record.RootLost, &record.Started, &record.Frozen
		pool.StartedReason = record.StartedReason
	}
	return nil
}

// describeProvider is what disco-vm's driver says of the sandbox's machine:
// its ID, its name and the state the driver reads. The provider's own status
// and exit reason, which the driver reads and drops, need a method of
// machine.Driver it does not have yet (ADR 26-12-12-243 §6).
func (r *MachineSandboxRuntime) describeProvider(ctx context.Context, sandboxID string) (sandboxdiagnostic.Provider, error) {
	var provider sandboxdiagnostic.Provider
	inst, err := r.instance(ctx, sandboxID)
	if errors.Is(err, ErrNotFound) {
		return provider, fmt.Errorf("the %s driver has no machine of this discobox", r.engine.Driver.Name())
	}
	if err != nil {
		return provider, err
	}
	provider.ID, provider.Name = inst.ID, inst.Name
	state, err := r.engine.Driver.State(ctx, inst)
	if err != nil {
		return provider, fmt.Errorf("read the machine's state: %w", err)
	}
	provider.State = string(state)
	return provider, nil
}

// guestCommands runs commands in the sandbox's machine as its administrator.
func (r *MachineSandboxRuntime) guestCommands(ctx context.Context, sandboxID string) (guestCommand, error) {
	inst, err := r.instance(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("the discobox cannot be asked: %w", err)
	}
	if state := r.engine.State(ctx, inst); state != engine.Running {
		return nil, fmt.Errorf("the discobox cannot be asked: its machine is %s", state)
	}
	guest, err := r.engine.Guest(ctx, inst)
	if err != nil {
		return nil, fmt.Errorf("the discobox cannot be asked: %w", err)
	}
	return func(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
		return machine.Run(ctx, guest, machine.ExecRequest{Argv: argv}, nil, stdout, stderr)
	}, nil
}
