// Package ghostty binds the snapshot encoder in the portable libghostty-vt module.
package ghostty

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

const MaxSnapshot = 16 << 20

//go:embed ghostty-vt-1.0.2-small.wasm
var module []byte

var engine = sync.OnceValues(compile)

type runtime struct {
	wasm wazero.Runtime
	code wazero.CompiledModule
}

func compile() (runtime, error) {
	ctx := context.Background()
	wasm := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().
		WithMemoryLimitPages(2048).WithCloseOnContextDone(true))
	_, err := wasm.NewHostModuleBuilder("env").NewFunctionBuilder().
		WithFunc(func(uint32, uint32) {}).Export("log").Instantiate(ctx)
	if err == nil {
		var code wazero.CompiledModule
		code, err = wasm.CompileModule(ctx, module)
		if err == nil {
			return runtime{wasm, code}, nil
		}
	}
	_ = wasm.Close(ctx)
	return runtime{}, err
}

// Snapshot initializes an emulator from the shim's fenced VT replay and
// encodes the result with Ghostty's own snapshot writer. Each invocation has
// isolated memory so a closed or stalled terminal cannot affect another.
func Snapshot(ctx context.Context, cols, rows uint16, vt []byte) ([]byte, error) {
	engine, err := engine()
	if err != nil {
		return nil, fmt.Errorf("compile Ghostty VT: %w", err)
	}
	instance, err := engine.wasm.InstantiateModule(ctx, engine.code, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return nil, fmt.Errorf("instantiate Ghostty VT: %w", err)
	}
	defer func() { _ = instance.Close(ctx) }()
	return encode(ctx, instance, cols, rows, vt)
}

func encode(ctx context.Context, instance api.Module, cols, rows uint16, vt []byte) ([]byte, error) {
	// The instance is per snapshot, so closing it releases every allocation,
	// including libghostty's opaque terminal and output buffer.
	scratch, err := call(ctx, instance, "ghostty_wasm_alloc", uint64(8+len(vt)))
	if err != nil {
		return nil, fmt.Errorf("allocate Ghostty snapshot scratch: %w", err)
	}
	if scratch == 0 {
		return nil, fmt.Errorf("could not allocate Ghostty snapshot scratch")
	}
	memory := instance.Memory()
	if !memory.Write(uint32(scratch+8), vt) {
		return nil, fmt.Errorf("copy terminal replay to Ghostty VT")
	}
	result, err := call(ctx, instance, "ghostty_terminal_new", 0, scratch, uint64(cols), uint64(rows))
	if err != nil {
		return nil, err
	}
	if result != 0 {
		return nil, fmt.Errorf("initialize Ghostty terminal: error code %d", int32(result))
	}
	terminal, ok := memory.ReadUint32Le(uint32(scratch))
	if !ok || terminal == 0 {
		return nil, fmt.Errorf("read Ghostty terminal handle")
	}
	if len(vt) != 0 {
		if _, err := call(ctx, instance, "ghostty_terminal_vt_write", uint64(terminal), scratch+8, uint64(len(vt))); err != nil {
			return nil, err
		}
	}
	result, err = call(ctx, instance, "ghostty_snapshot_encode_alloc", uint64(terminal), 0, scratch, scratch+4)
	if err != nil {
		return nil, err
	}
	if result != 0 {
		return nil, fmt.Errorf("encode Ghostty snapshot: error code %d", int32(result))
	}
	pointer, ptrOK := memory.ReadUint32Le(uint32(scratch))
	size, sizeOK := memory.ReadUint32Le(uint32(scratch + 4))
	if !ptrOK || !sizeOK || size == 0 || size > MaxSnapshot {
		return nil, fmt.Errorf("invalid Ghostty snapshot size %d", size)
	}
	resultBytes, ok := memory.Read(pointer, size)
	if !ok {
		return nil, fmt.Errorf("read Ghostty snapshot from module memory")
	}
	return bytes.Clone(resultBytes), nil
}

func call(ctx context.Context, instance api.Module, name string, args ...uint64) (uint64, error) {
	fn := instance.ExportedFunction(name)
	if fn == nil {
		return 0, fmt.Errorf("missing Ghostty VT export %s", name)
	}
	values, err := fn.Call(ctx, args...)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if len(values) == 0 {
		return 0, nil
	}
	return values[0], nil
}
