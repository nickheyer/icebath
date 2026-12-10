package document

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// Embedded anydoc 0.2.4 WASI converter (exports: anydoc_alloc, anydoc_dealloc, anydoc_to_markdown returning ptr<<32 | len).
//
//go:embed anydoc.wasm
var anydocWasm []byte

// Status codes written by anydoc_to_markdown.
const (
	statusConverted    = 0
	statusFailed       = 1
	statusUnrecognized = 2
)

// convertError captures an error payload from anydoc (plus 1-based page numbers for NeedsOcr).
type convertError struct {
	kind    string
	message string
	pages   []int
}

func (e *convertError) Error() string { return e.message }

// Cache returns the directory storing compiled wazero converter code, or empty if unavailable.
func Cache() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "icebath", "wazero")
}

// module compiles the embedded Wasm module on first use and caches native code on disk.
func (r *Reader) module(ctx context.Context) (wazero.Runtime, wazero.CompiledModule, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.compiled != nil {
		return r.runtime, r.compiled, nil
	}
	// Detach cancellation because subsequent calls share this compiled runtime.
	ctx = context.WithoutCancel(ctx)
	config := wazero.NewRuntimeConfig().WithCloseOnContextDone(true)
	var cache wazero.CompilationCache
	if dir := Cache(); dir != "" {
		if c, err := wazero.NewCompilationCacheWithDir(dir); err == nil {
			cache, config = c, config.WithCompilationCache(c)
		}
	}
	runtime := wazero.NewRuntimeWithConfig(ctx, config)
	compiled, err := compile(ctx, runtime)
	if err != nil {
		runtime.Close(ctx)
		if cache != nil {
			cache.Close(ctx)
		}
		return nil, nil, err
	}
	r.runtime, r.compiled = runtime, compiled
	return runtime, compiled, nil
}

func compile(ctx context.Context, runtime wazero.Runtime) (wazero.CompiledModule, error) {
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, runtime); err != nil {
		return nil, err
	}
	return runtime.CompileModule(ctx, anydocWasm)
}

// markdown converts data to Markdown in a fresh Wasm instance, using ext (without leading dot) as a format fallback.
func (r *Reader) markdown(ctx context.Context, data []byte, ext string) (string, error) {
	runtime, compiled, err := r.module(ctx)
	if err != nil {
		return "", fmt.Errorf("anydoc module failed to compile: %w", err)
	}
	var stderr bytes.Buffer
	mod, err := runtime.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStderr(&stderr))
	if err != nil {
		return "", fmt.Errorf("anydoc module failed to start: %w", err)
	}
	// Closing the module instance frees guest allocations.
	defer mod.Close(ctx)
	alloc, convert := mod.ExportedFunction("anydoc_alloc"), mod.ExportedFunction("anydoc_to_markdown")
	if alloc == nil || convert == nil {
		return "", errors.New("anydoc module does not export the expected functions")
	}
	dataPtr, err := guestWrite(ctx, mod, alloc, data)
	if err != nil {
		return "", err
	}
	extPtr, err := guestWrite(ctx, mod, alloc, []byte(ext))
	if err != nil {
		return "", err
	}
	statusPtr, err := guestWrite(ctx, mod, alloc, make([]byte, 4))
	if err != nil {
		return "", err
	}
	results, err := convert.Call(ctx, uint64(dataPtr), uint64(len(data)), uint64(extPtr), uint64(len(ext)), 1, uint64(statusPtr))
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("anydoc conversion trapped: %w: %s", err, msg)
		}
		return "", fmt.Errorf("anydoc conversion trapped: %w", err)
	}
	outPtr, outLen := uint32(results[0]>>32), uint32(results[0])
	out := ""
	if outLen > 0 {
		text, ok := mod.Memory().Read(outPtr, outLen)
		if !ok {
			return "", errors.New("anydoc returned an unreadable result")
		}
		out = string(text)
	}
	status, ok := mod.Memory().ReadUint32Le(statusPtr)
	if !ok {
		return "", errors.New("anydoc returned an unreadable status")
	}
	switch status {
	case statusConverted:
		return out, nil
	case statusUnrecognized:
		return "", ErrNotDocument
	case statusFailed:
		return "", convertFailure(out)
	}
	return "", fmt.Errorf("anydoc returned unknown status %d", status)
}

// convertFailure parses a NUL-separated error payload from anydoc.
func convertFailure(payload string) error {
	fields := strings.Split(payload, "\x00")
	if len(fields) < 2 {
		return fmt.Errorf("anydoc returned an unreadable error payload %q", payload)
	}
	failure := &convertError{kind: fields[0], message: fields[1]}
	if len(fields) == 4 {
		for _, page := range strings.Split(fields[2], ",") {
			if page == "" {
				continue
			}
			n, err := strconv.Atoi(page)
			if err != nil {
				return fmt.Errorf("anydoc returned an unreadable page list %q", fields[2])
			}
			failure.pages = append(failure.pages, n)
		}
	}
	return failure
}

// guestWrite allocates and copies data into guest memory, returning 0 for empty input.
func guestWrite(ctx context.Context, mod api.Module, alloc api.Function, data []byte) (uint32, error) {
	if len(data) == 0 {
		return 0, nil
	}
	res, err := alloc.Call(ctx, uint64(len(data)))
	if err != nil {
		return 0, fmt.Errorf("anydoc allocation failed: %w", err)
	}
	ptr := uint32(res[0])
	if ptr == 0 || !mod.Memory().Write(ptr, data) {
		return 0, errors.New("anydoc allocation failed")
	}
	return ptr, nil
}
